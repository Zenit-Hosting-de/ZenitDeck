package helm

import (
	"fmt"
	"sort"
	"strings"

	"github.com/pmezard/go-difflib/difflib"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/releaseutil"
	"sigs.k8s.io/yaml"
)

// ChangeAction is the kind of a resource change.
type ChangeAction string

// Change actions.
const (
	ChangeCreate ChangeAction = "create"
	ChangeUpdate ChangeAction = "update"
	ChangeDelete ChangeAction = "delete"
)

// ResourceChange is a changed resource between two manifests.
type ResourceChange struct {
	Action     ChangeAction
	APIVersion string
	Kind       string
	Namespace  string
	Name       string
	// Diff is a unified diff (Secret data redacted).
	Diff          string
	DiffTruncated bool
}

// resource is one parsed document of a manifest.
type resource struct {
	APIVersion, Kind, Namespace, Name string
	// Text is the canonical (re-marshaled, redacted) YAML.
	Text string
}

func (r resource) key() string {
	return r.APIVersion + "|" + r.Kind + "|" + r.Namespace + "|" + r.Name
}

// maxDiffLines bounds the input of one resource diff (difflib is quadratic
// in the worst case).
const maxDiffLines = 20000

const (
	redactedPlaceholder   = "[REDACTED]"
	unparsablePlaceholder = "# (unparsable manifest document redacted)\n"
)

// redactedValue replaces a Secret value with a constant non-reversible
// placeholder so diffs reveal neither the value, its length, nor a hash that
// could be attacked offline or used as an equality oracle.
func redactedValue() string {
	return redactedPlaceholder
}

func isSensitiveAnnotation(key string, isSecret bool) bool {
	lk := strings.ToLower(key)
	if strings.Contains(lk, "last-applied-configuration") {
		return true
	}
	if !isSecret {
		return false
	}
	for _, tok := range []string{
		"password", "token", "secret", "credential",
		"private-key", "api-key", "apikey", "client-secret", "authorization",
	} {
		if strings.Contains(lk, tok) {
			return true
		}
	}
	return false
}

// redactObject recursively redacts Secret fields (including Secrets nested
// inside List, SecretList, or any object with an items slice) and strips
// sensitive annotations such as kubectl.kubernetes.io/last-applied-configuration.
func redactObject(m map[string]any, forceSecret bool) {
	isSecret := forceSecret
	isSecretList := false
	isList := false
	for k, v := range m {
		if !strings.EqualFold(k, "kind") {
			continue
		}
		kind, ok := v.(string)
		if !ok {
			continue
		}
		lk := strings.ToLower(strings.TrimSpace(kind))
		if lk == "secret" {
			isSecret = true
		}
		if lk == "secretlist" {
			isSecretList = true
		}
		if lk == "list" || strings.HasSuffix(lk, "list") {
			isList = true
		}
	}
	hasItems := false
	for k, v := range m {
		if !strings.EqualFold(k, "items") {
			continue
		}
		if _, ok := v.([]any); ok {
			hasItems = true
			break
		}
	}

	if isSecret {
		for k, val := range m {
			if !strings.EqualFold(k, "data") && !strings.EqualFold(k, "stringData") {
				continue
			}
			if val == nil {
				continue
			}
			if data, ok := val.(map[string]any); ok {
				for dk := range data {
					data[dk] = redactedValue()
				}
			} else {
				m[k] = redactedValue()
			}
		}
	}
	if isSecret || isList || hasItems {
		for k, v := range m {
			if !strings.EqualFold(k, "metadata") {
				continue
			}
			md, ok := v.(map[string]any)
			if !ok {
				continue
			}
			for mk, mv := range md {
				if !strings.EqualFold(mk, "annotations") {
					continue
				}
				if ann, ok := mv.(map[string]any); ok {
					for ak := range ann {
						if isSensitiveAnnotation(ak, isSecret) {
							ann[ak] = redactedValue()
						}
					}
				} else if isSecret && mv != nil {
					md[mk] = redactedValue()
				}
			}
		}
	}
	if hasItems {
		for k, v := range m {
			if !strings.EqualFold(k, "items") {
				continue
			}
			items, ok := v.([]any)
			if !ok {
				continue
			}
			for _, it := range items {
				if item, ok := it.(map[string]any); ok {
					redactObject(item, forceSecret || isSecretList)
				}
			}
		}
	}
}

// parseManifest splits a rendered manifest into canonical resources (in
// Helm's document order). Secret data, stringData, sensitive annotations, and
// Secrets nested in List/SecretList items are redacted. Unparsable documents
// are replaced with a safe redacted placeholder and never returned raw.
func parseManifest(manifest string) []resource {
	docs := releaseutil.SplitManifests(manifest)
	keys := make([]string, 0, len(docs))
	for k := range docs {
		keys = append(keys, k)
	}
	sort.Sort(releaseutil.BySplitManifestsOrder(keys))
	var out []resource
	for i, k := range keys {
		doc := docs[k]
		if strings.TrimSpace(stripComments(doc)) == "" {
			continue
		}
		var m map[string]any
		if err := yaml.Unmarshal([]byte(doc), &m); err != nil || m == nil {
			out = append(out, resource{Kind: "(unparsable)", Name: fmt.Sprintf("document-%d", i), Text: unparsablePlaceholder})
			continue
		}
		r := resource{}
		r.APIVersion, _ = m["apiVersion"].(string)
		r.Kind, _ = m["kind"].(string)
		if md, ok := m["metadata"].(map[string]any); ok {
			r.Name, _ = md["name"].(string)
			r.Namespace, _ = md["namespace"].(string)
		}
		redactObject(m, false)
		b, err := yaml.Marshal(m)
		if err != nil {
			out = append(out, resource{Kind: "(unparsable)", Name: fmt.Sprintf("document-%d", i), Text: unparsablePlaceholder})
			continue
		}
		r.Text = string(b)
		out = append(out, r)
	}
	return out
}

func stripComments(doc string) string {
	var b strings.Builder
	for _, l := range strings.Split(doc, "\n") {
		if t := strings.TrimSpace(l); t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return b.String()
}

// RedactManifest returns the manifest as canonical YAML documents with
// Secret data redacted.
func RedactManifest(manifest string) string {
	var b strings.Builder
	for _, r := range parseManifest(manifest) {
		b.WriteString("---\n")
		b.WriteString(r.Text)
		if !strings.HasSuffix(r.Text, "\n") {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// fullManifest returns the manifest of a release including its hooks.
func fullManifest(rel *release.Release) string {
	if rel == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(rel.Manifest)
	for _, h := range rel.Hooks {
		if h == nil {
			continue
		}
		b.WriteString("\n---\n")
		b.WriteString(h.Manifest)
	}
	return b.String()
}

// DiffManifests compares two manifests per resource. maxDiffBytes bounds the
// diff text of one resource.
func DiffManifests(oldManifest, newManifest string, maxDiffBytes int) (changes []ResourceChange, unchanged int) {
	oldRes := map[string]resource{}
	for _, r := range parseManifest(oldManifest) {
		oldRes[r.key()] = r
	}
	seen := map[string]bool{}
	for _, n := range parseManifest(newManifest) {
		k := n.key()
		if seen[k] {
			continue // duplicate document: Helm fails on it anyway
		}
		seen[k] = true
		o, ok := oldRes[k]
		switch {
		case !ok:
			changes = append(changes, newChange(ChangeCreate, n, "", n.Text, maxDiffBytes))
		case o.Text == n.Text:
			unchanged++
		default:
			changes = append(changes, newChange(ChangeUpdate, n, o.Text, n.Text, maxDiffBytes))
		}
	}
	for k, o := range oldRes {
		if !seen[k] {
			changes = append(changes, newChange(ChangeDelete, o, o.Text, "", maxDiffBytes))
		}
	}
	order := map[ChangeAction]int{ChangeCreate: 0, ChangeUpdate: 1, ChangeDelete: 2}
	sort.SliceStable(changes, func(i, j int) bool {
		a, b := changes[i], changes[j]
		if order[a.Action] != order[b.Action] {
			return order[a.Action] < order[b.Action]
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.Name < b.Name
	})
	return changes, unchanged
}

func newChange(a ChangeAction, r resource, oldText, newText string, maxDiffBytes int) ResourceChange {
	c := ResourceChange{Action: a, APIVersion: r.APIVersion, Kind: r.Kind, Namespace: r.Namespace, Name: r.Name}
	c.Diff, c.DiffTruncated = unifiedDiff(r, oldText, newText, maxDiffBytes)
	return c
}

func unifiedDiff(r resource, oldText, newText string, maxBytes int) (string, bool) {
	a, b := difflib.SplitLines(oldText), difflib.SplitLines(newText)
	if oldText == "" {
		a = nil
	}
	if newText == "" {
		b = nil
	}
	if len(a) > maxDiffLines || len(b) > maxDiffLines {
		return fmt.Sprintf("(resource too large for a diff: %d -> %d lines)\n", len(a), len(b)), true
	}
	name := r.Kind + "/" + r.Name
	if r.Namespace != "" {
		name = r.Namespace + "/" + name
	}
	s, err := difflib.GetUnifiedDiffString(difflib.UnifiedDiff{A: a, B: b, FromFile: "current/" + name, ToFile: "planned/" + name, Context: 3})
	if err != nil {
		return "(diff failed)\n", true
	}
	return clipText(s, maxBytes)
}
