package informers

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"sort"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Secrets are never cached (ARCHITECTURE.md 5.2): they are read on demand
// with the user's identity and their values are masked before they leave the
// panel, unless one value is revealed explicitly (audited by the caller).

// MaskedValue replaces Secret values in masked objects.
const MaskedValue = "********"

// lastApplied is the kubectl annotation that holds the full last applied
// object (Secret values included) in clear text.
const lastApplied = "kubectl.kubernetes.io/last-applied-configuration"

// Errors of the Secret helpers.
var (
	ErrInvalidSecretKey = errors.New("invalid secret key")
	ErrSecretKeyMissing = errors.New("secret has no such key")
)

var secretKeyRe = regexp.MustCompile(`^[-._a-zA-Z0-9]+$`)

// ValidateSecretKey checks a key of Secret data.
func ValidateSecretKey(k string) error {
	if k == "" || len(k) > 253 || !secretKeyRe.MatchString(k) {
		return ErrInvalidSecretKey
	}
	return nil
}

// IsSecretObject reports whether o is a core/v1 Secret.
func IsSecretObject(o *unstructured.Unstructured) bool {
	gvk := o.GroupVersionKind()
	return gvk.Group == "" && gvk.Kind == "Secret"
}

// MaskSecret replaces every value of data and stringData and the
// last-applied-configuration annotation by MaskedValue. It returns the sorted keys.
// o is modified in place.
func MaskSecret(o *unstructured.Unstructured) []string {
	keys := map[string]struct{}{}
	for _, field := range []string{"data", "stringData"} {
		m, ok := o.Object[field].(map[string]any)
		if !ok {
			delete(o.Object, field) // absent, or an unexpected shape: drop it entirely
			continue
		}
		for k := range m {
			m[k] = MaskedValue
			keys[k] = struct{}{}
		}
	}
	if ann := o.GetAnnotations(); ann != nil {
		if _, ok := ann[lastApplied]; ok {
			ann[lastApplied] = MaskedValue
			o.SetAnnotations(ann)
		}
	}
	out := make([]string, 0, len(keys))
	for k := range keys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// MaskIfSecret masks o when it is a Secret and reports whether it did.
func MaskIfSecret(o *unstructured.Unstructured) bool {
	if o == nil || !IsSecretObject(o) {
		return false
	}
	MaskSecret(o)
	return true
}

// SecretValue returns the decoded value of key (data, or stringData as
// returned by some admission setups).
func SecretValue(o *unstructured.Unstructured, key string) ([]byte, error) {
	if err := ValidateSecretKey(key); err != nil {
		return nil, err
	}
	if m, ok := o.Object["data"].(map[string]any); ok {
		if v, ok := m[key]; ok {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("secret value of %q is not a string", key)
			}
			b, err := base64.StdEncoding.DecodeString(s)
			if err != nil {
				return nil, fmt.Errorf("secret value of %q is not base64: %w", key, err)
			}
			return b, nil
		}
	}
	if m, ok := o.Object["stringData"].(map[string]any); ok {
		if v, ok := m[key].(string); ok {
			return []byte(v), nil
		}
	}
	return nil, ErrSecretKeyMissing
}

// ReadSecret reads a Secret impersonated as u (never from a cache).
func ReadSecret(ctx context.Context, clients UserClients, clusterID uuid.UUID, u User, namespace, name string) (*unstructured.Unstructured, error) {
	if err := ValidateNamespace(namespace, false); err != nil {
		return nil, err
	}
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	dyn, err := clients.UserDynamic(clusterID, u)
	if err != nil {
		return nil, err
	}
	return dyn.Resource(SecretsGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
}
