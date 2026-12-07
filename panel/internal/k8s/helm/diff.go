package helm

import (
	"crypto/sha256"
	"encoding/hex"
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

// redactedValue replaces a Secret value; the short hash shows whether it
// changed without revealing it.
func redactedValue(v any) string {
	sum := sha256.Sum256([]byte(fmt.Sprint(v)))
	return "(redacted, sha256:" + hex.EncodeToString(sum[:6]) + ")"
}

// parseManifest splits a rendered manifest into canonical resources (in
// Helm's document order). Secret data and stringData values are redacted.
// Unparsable documents are kept under a synthetic key.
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
			out = append(out, resource{Kind: "(unparsable)", Name: fmt.Sprintf("document-%d", i), Text: doc})
			continue
		}
		r := resource{}
		r.APIVersion, _ = m["apiVersion"].(string)
		r.Kind, _ = m["kind"].(string)
		if md, ok := m["metadata"].(map[string]any); ok {
			r.Name, _ = md["name"].(string)
			r.Namespace, _ = md["namespace"].(string)
		}
		if r.Kind == "Secret" && (r.APIVersion == "v1" || r.APIVersion == "") {
			for _, f := range []string{"data", "stringData"} {
				if data, ok := m[f].(map[string]any); ok {
					for dk, dv := range data {
						data[dk] = redactedValue(dv)
					}
				}
			}
		}
		b, err := yaml.Marshal(m)
		if err != nil {
			out = append(out, resource{Kind: "(unparsable)", Name: fmt.Sprintf("document-%d", i), Text: doc})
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
