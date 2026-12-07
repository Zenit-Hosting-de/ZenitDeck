package nodes

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// ErrInvalid wraps validation errors of requests.
var ErrInvalid = errors.New("invalid request")

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

var (
	// dnsSubdomainRe is a lowercase DNS subdomain (RFC 1123), like node names.
	dnsSubdomainRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
)

// ValidateNodeName checks a node name (DNS subdomain, at most 253
// characters).
func ValidateNodeName(n string) error {
	if len(n) == 0 || len(n) > 253 || !dnsSubdomainRe.MatchString(n) {
		return invalidf("invalid node name")
	}
	return nil
}

// keyDomain returns the prefix (domain) of a qualified key ("" without).
func keyDomain(key string) string {
	if i := strings.IndexByte(key, '/'); i >= 0 {
		return key[:i]
	}
	return ""
}

// inDomains reports whether domain is one of ds or a subdomain of one.
func inDomains(domain string, ds []string) bool {
	if domain == "" {
		return false
	}
	for _, d := range ds {
		if domain == d || strings.HasSuffix(domain, "."+d) {
			return true
		}
	}
	return false
}

// LabelProtected reports whether a label key may not be changed.
func (c Config) LabelProtected(key string) bool {
	d := keyDomain(key)
	return inDomains(d, c.ProtectedLabelDomains) && !inDomains(d, c.AllowedLabelDomains)
}

// TaintProtected reports whether a taint is managed by Kubernetes.
func (c Config) TaintProtected(key string) bool {
	return inDomains(keyDomain(key), c.ProtectedTaintDomains)
}

// LabelChange is a validated label merge.
type LabelChange struct {
	Set    map[string]string
	Remove []string
}

// ValidateLabels checks a label change: qualified keys, valid values, no
// protected keys, no key both set and removed.
func (c Config) ValidateLabels(set map[string]string, remove []string) (LabelChange, error) {
	if len(set)+len(remove) == 0 {
		return LabelChange{}, invalidf("no label changes")
	}
	if len(set)+len(remove) > c.MaxLabelChanges {
		return LabelChange{}, invalidf("at most %d label changes per request", c.MaxLabelChanges)
	}
	out := LabelChange{Set: map[string]string{}}
	for k, v := range set {
		if errs := validation.IsQualifiedName(k); len(errs) > 0 {
			return LabelChange{}, invalidf("label key %q: %s", clip(k, 80), errs[0])
		}
		if errs := validation.IsValidLabelValue(v); len(errs) > 0 {
			return LabelChange{}, invalidf("label value of %q: %s", k, errs[0])
		}
		if c.LabelProtected(k) {
			return LabelChange{}, invalidf("label %q is managed by Kubernetes and cannot be changed", k)
		}
		out.Set[k] = v
	}
	seen := map[string]bool{}
	for _, k := range remove {
		if errs := validation.IsQualifiedName(k); len(errs) > 0 {
			return LabelChange{}, invalidf("label key %q: %s", clip(k, 80), errs[0])
		}
		if c.LabelProtected(k) {
			return LabelChange{}, invalidf("label %q is managed by Kubernetes and cannot be removed", k)
		}
		if _, ok := out.Set[k]; ok {
			return LabelChange{}, invalidf("label %q is both set and removed", k)
		}
		if !seen[k] {
			seen[k] = true
			out.Remove = append(out.Remove, k)
		}
	}
	slices.Sort(out.Remove)
	return out, nil
}

// Taint is a node taint.
type Taint struct {
	Key       string
	Value     string
	Effect    string
	Protected bool
}

var taintEffects = []string{string(corev1.TaintEffectNoSchedule), string(corev1.TaintEffectPreferNoSchedule), string(corev1.TaintEffectNoExecute)}

// ValidateTaints checks the desired user taints: qualified keys, label-like
// values, known effects, no protected keys, no duplicate key+effect.
func (c Config) ValidateTaints(ts []Taint) ([]corev1.Taint, error) {
	if len(ts) > c.MaxTaints {
		return nil, invalidf("at most %d taints", c.MaxTaints)
	}
	out := make([]corev1.Taint, 0, len(ts))
	seen := map[string]bool{}
	for _, t := range ts {
		if errs := validation.IsQualifiedName(t.Key); len(errs) > 0 {
			return nil, invalidf("taint key %q: %s", clip(t.Key, 80), errs[0])
		}
		if t.Value != "" {
			if errs := validation.IsValidLabelValue(t.Value); len(errs) > 0 {
				return nil, invalidf("taint value of %q: %s", t.Key, errs[0])
			}
		}
		if !slices.Contains(taintEffects, t.Effect) {
			return nil, invalidf("taint effect of %q must be NoSchedule, PreferNoSchedule or NoExecute", t.Key)
		}
		if c.TaintProtected(t.Key) {
			return nil, invalidf("taint %q is managed by Kubernetes and cannot be set", t.Key)
		}
		id := t.Key + "\x00" + t.Effect
		if seen[id] {
			return nil, invalidf("taint %q with effect %s listed twice", t.Key, t.Effect)
		}
		seen[id] = true
		out = append(out, corev1.Taint{Key: t.Key, Value: t.Value, Effect: corev1.TaintEffect(t.Effect)})
	}
	return out, nil
}

// MergeTaints keeps the protected taints of the node and replaces the others
// with desired.
func (c Config) MergeTaints(current []corev1.Taint, desired []corev1.Taint) []corev1.Taint {
	var out []corev1.Taint
	for _, t := range current {
		if c.TaintProtected(t.Key) {
			out = append(out, t)
		}
	}
	return append(out, desired...)
}

// clip cleans and bounds untrusted text (valid UTF-8, no NUL).
func clip(s string, n int) string { return textutil.Clean(s, n) }
