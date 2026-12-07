package informers

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Input validation for everything that ends up in a Kubernetes API path or
// query (SECURITY.md 4.3: validate every parameter strictly).
var (
	// DNS-1123 subdomain (API groups, most object names).
	subdomainRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	// DNS-1123 label (namespaces, container names, versions).
	labelRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	// Resource (plural) names: lowercase, digits, dashes.
	resourceRe = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	// Object names: path-safe superset of DNS subdomains that also covers
	// RBAC objects ("system:controller:x") and other non DNS names.
	objectNameRe = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9_.:@]*[A-Za-z0-9])?$`)
	// Kinds are CamelCase identifiers.
	kindRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)
)

// Errors.
var (
	ErrInvalidGVR       = errors.New("invalid resource (group/version/resource)")
	ErrInvalidNamespace = errors.New("invalid namespace")
	ErrInvalidName      = errors.New("invalid object name")
	ErrInvalidSelector  = errors.New("invalid selector")
)

// MaxSelectorLen bounds label and field selectors.
const MaxSelectorLen = 1024

// SecretsGVR is core/v1 secrets.
var SecretsGVR = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

// IsSecret reports whether gvr are core Secrets (any version).
func IsSecret(gvr schema.GroupVersionResource) bool {
	return gvr.Group == "" && gvr.Resource == "secrets"
}

// GVR converts the configuration entry.
func (g GVRConfig) GVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: g.Group, Version: g.Version, Resource: g.Resource}
}

// ValidateGVR checks group (empty for core), version and resource. Resources
// with a subresource ("pods/log") are refused.
func ValidateGVR(gvr schema.GroupVersionResource) error {
	switch {
	case gvr.Group != "" && (len(gvr.Group) > 253 || !subdomainRe.MatchString(gvr.Group)):
		return fmt.Errorf("%w: group %q", ErrInvalidGVR, clip(gvr.Group))
	case len(gvr.Version) == 0 || len(gvr.Version) > 63 || !labelRe.MatchString(gvr.Version):
		return fmt.Errorf("%w: version %q", ErrInvalidGVR, clip(gvr.Version))
	case len(gvr.Resource) == 0 || len(gvr.Resource) > 63 || !resourceRe.MatchString(gvr.Resource):
		return fmt.Errorf("%w: resource %q", ErrInvalidGVR, clip(gvr.Resource))
	}
	return nil
}

// ValidateNamespace checks a namespace; empty is allowed when allowEmpty.
func ValidateNamespace(ns string, allowEmpty bool) error {
	if ns == "" {
		if allowEmpty {
			return nil
		}
		return fmt.Errorf("%w: namespace required", ErrInvalidNamespace)
	}
	if len(ns) > 63 || !labelRe.MatchString(ns) {
		return fmt.Errorf("%w %q", ErrInvalidNamespace, clip(ns))
	}
	return nil
}

// ValidateName checks an object name.
func ValidateName(name string) error {
	if name == "" || len(name) > 253 || !objectNameRe.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Errorf("%w %q", ErrInvalidName, clip(name))
	}
	return nil
}

// ValidateLabel checks a DNS-1123 label (container names).
func ValidateLabel(s string) error {
	if s == "" || len(s) > 63 || !labelRe.MatchString(s) {
		return fmt.Errorf("invalid name %q", clip(s))
	}
	return nil
}

// ValidateKind checks a kind name.
func ValidateKind(s string) error {
	if s == "" || len(s) > 63 || !kindRe.MatchString(s) {
		return fmt.Errorf("invalid kind %q", clip(s))
	}
	return nil
}

// ParseLabelSelector parses a label selector ("" selects everything).
func ParseLabelSelector(s string) (labels.Selector, error) {
	if len(s) > MaxSelectorLen {
		return nil, fmt.Errorf("%w: label selector too long", ErrInvalidSelector)
	}
	sel, err := labels.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidSelector, err)
	}
	return sel, nil
}

// ParseFieldSelector parses a field selector ("" selects everything).
func ParseFieldSelector(s string) (fields.Selector, error) {
	if len(s) > MaxSelectorLen {
		return nil, fmt.Errorf("%w: field selector too long", ErrInvalidSelector)
	}
	sel, err := fields.ParseSelector(s)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidSelector, err)
	}
	return sel, nil
}

func clip(s string) string {
	if len(s) > 64 {
		return strings.ToValidUTF8(s[:64], "") + "…"
	}
	return s
}
