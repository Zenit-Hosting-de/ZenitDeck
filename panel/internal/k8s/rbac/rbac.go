// Package rbac maps ZenitDeck roles and users to Kubernetes RBAC
// (docs/ARCHITECTURE.md 5.4): the panel manages ClusterRoleBindings and
// RoleBindings labeled zenitdeck.io/managed=true and the ClusterRole
// zenitdeck-operator, computes the desired state from the defaults and the
// per-cluster overrides (k8s_role_bindings), detects drift and reconciles it.
//
// Default bindings:
//
//	zenitdeck:role:admin    -> ClusterRole cluster-admin
//	zenitdeck:role:operator -> ClusterRole zenitdeck-operator (edit + cordon/drain, no RBAC changes)
//	zenitdeck:role:readonly -> ClusterRole view
//
// Overrides: a binding of a role subject replaces the default binding of
// that role (several bindings per role are possible, cluster-wide or per
// namespace, so e.g. operators can be limited to some namespaces). A binding
// with a namespace becomes a RoleBinding in that namespace (referring to the
// ClusterRole), otherwise a ClusterRoleBinding. Bindings of user subjects
// (zenitdeck:user:<username>) are added to the role bindings.
//
// Writes go through the tunnel with the identity tunnel.RBACManagerIdentity
// (only clusters imported in mode full, whose import YAML grants the group
// zenitdeck:rbac-manager the RBAC rights); objects without the managed label
// are never changed.
package rbac

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/google/uuid"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
)

// Labels and names of managed objects.
const (
	ManagedLabel        = "zenitdeck.io/managed"
	ManagedValue        = "true"
	BindingIDAnnotation = "zenitdeck.io/binding-id"
	// OperatorClusterRole is the default ClusterRole of operators: an
	// aggregation of "edit" and OperatorNodesClusterRole.
	OperatorClusterRole = "zenitdeck-operator"
	// OperatorNodesClusterRole adds cordon/uncordon and drain (eviction).
	OperatorNodesClusterRole = "zenitdeck-operator-nodes"
	// AggregateToOperatorLabel selects the ClusterRoles aggregated into
	// zenitdeck-operator (besides the ones aggregated into edit).
	AggregateToOperatorLabel = "zenitdeck.io/aggregate-to-operator"
	aggregateToEditLabel     = "rbac.authorization.k8s.io/aggregate-to-edit"
)

// Subject kinds.
const (
	SubjectUser = "user"
	SubjectRole = "role"
)

// Errors.
var (
	ErrInvalidSubject     = errors.New("invalid subject")
	ErrInvalidClusterRole = errors.New("invalid ClusterRole name")
	ErrInvalidNamespace   = errors.New("invalid namespace")
)

var (
	clusterRoleRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9:._-]{0,251}[a-z0-9])?$`)
	namespaceRe   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// Binding is one ZenitDeck role binding (default or override).
type Binding struct {
	// ID of the override (uuid.Nil for defaults).
	ID uuid.UUID
	// Namespace ("" = cluster-wide).
	Namespace   string
	SubjectKind string
	// Subject is a ZenitDeck role (admin|operator|readonly) or username.
	Subject     string
	ClusterRole string
	Default     bool
}

// Validate checks a binding.
func (b Binding) Validate() error {
	switch b.SubjectKind {
	case SubjectRole:
		if !isRole(b.Subject) {
			return fmt.Errorf("%w: unknown role %q", ErrInvalidSubject, b.Subject)
		}
	case SubjectUser:
		if err := tunnel.ValidateUsername(b.Subject); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidSubject, err)
		}
	default:
		return fmt.Errorf("%w: kind must be user or role", ErrInvalidSubject)
	}
	if !clusterRoleRe.MatchString(b.ClusterRole) {
		return ErrInvalidClusterRole
	}
	if b.Namespace != "" && !namespaceRe.MatchString(b.Namespace) {
		return ErrInvalidNamespace
	}
	return nil
}

func isRole(s string) bool {
	for _, r := range tunnel.Roles {
		if r == s {
			return true
		}
	}
	return false
}

// KubernetesSubject returns the RBAC subject of a binding.
func (b Binding) KubernetesSubject() rbacv1.Subject {
	if b.SubjectKind == SubjectUser {
		return rbacv1.Subject{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: tunnel.UserPrefix + b.Subject}
	}
	return rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: tunnel.RolePrefix + b.Subject}
}

// ObjectName is the deterministic name of the binding object.
func (b Binding) ObjectName() string {
	n := "zenitdeck:" + b.SubjectKind + ":" + b.Subject + ":" + b.ClusterRole
	if len(n) <= 200 {
		return n
	}
	sum := sha256.Sum256([]byte(n))
	return "zenitdeck:" + b.SubjectKind + ":" + hex.EncodeToString(sum[:12])
}

// Defaults returns the default bindings.
func Defaults() []Binding {
	return []Binding{
		{SubjectKind: SubjectRole, Subject: "admin", ClusterRole: "cluster-admin", Default: true},
		{SubjectKind: SubjectRole, Subject: "operator", ClusterRole: OperatorClusterRole, Default: true},
		{SubjectKind: SubjectRole, Subject: "readonly", ClusterRole: "view", Default: true},
	}
}

// Effective returns the bindings in force: the overrides plus the defaults
// of the roles without override, sorted.
func Effective(overrides []Binding) []Binding {
	overridden := map[string]bool{}
	var out []Binding
	for _, b := range overrides {
		b.Default = false
		if b.SubjectKind == SubjectRole {
			overridden[b.Subject] = true
		}
		out = append(out, b)
	}
	for _, d := range Defaults() {
		if !overridden[d.Subject] {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		if a.SubjectKind != b.SubjectKind {
			return a.SubjectKind < b.SubjectKind
		}
		if a.Subject != b.Subject {
			return a.Subject < b.Subject
		}
		return a.ClusterRole < b.ClusterRole
	})
	return out
}

// Desired is the managed RBAC state of a cluster.
type Desired struct {
	ClusterRoles        []rbacv1.ClusterRole
	ClusterRoleBindings []rbacv1.ClusterRoleBinding
	RoleBindings        []rbacv1.RoleBinding
}

func managedMeta(name, ns string, id uuid.UUID) metav1.ObjectMeta {
	m := metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{ManagedLabel: ManagedValue}}
	if id != uuid.Nil {
		m.Annotations = map[string]string{BindingIDAnnotation: id.String()}
	}
	return m
}

// OperatorClusterRoles returns zenitdeck-operator and zenitdeck-operator-nodes.
func OperatorClusterRoles() []rbacv1.ClusterRole {
	agg := managedMeta(OperatorClusterRole, "", uuid.Nil)
	nodes := managedMeta(OperatorNodesClusterRole, "", uuid.Nil)
	nodes.Labels[AggregateToOperatorLabel] = "true"
	return []rbacv1.ClusterRole{
		{
			TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "ClusterRole"},
			ObjectMeta: agg,
			AggregationRule: &rbacv1.AggregationRule{ClusterRoleSelectors: []metav1.LabelSelector{
				{MatchLabels: map[string]string{aggregateToEditLabel: "true"}},
				{MatchLabels: map[string]string{AggregateToOperatorLabel: "true"}},
			}},
		},
		{
			TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "ClusterRole"},
			ObjectMeta: nodes,
			Rules: []rbacv1.PolicyRule{
				{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"get", "list", "watch", "patch", "update"}},
				{APIGroups: []string{""}, Resources: []string{"pods/eviction"}, Verbs: []string{"create"}},
			},
		},
	}
}

// DesiredState computes the managed objects for the given overrides.
func DesiredState(overrides []Binding) (Desired, error) {
	for _, b := range overrides {
		if err := b.Validate(); err != nil {
			return Desired{}, err
		}
	}
	d := Desired{ClusterRoles: OperatorClusterRoles()}
	seen := map[string]bool{}
	for _, b := range Effective(overrides) {
		name := b.ObjectName()
		key := b.Namespace + "/" + name
		if seen[key] {
			continue // identical binding twice
		}
		seen[key] = true
		ref := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: b.ClusterRole}
		subj := []rbacv1.Subject{b.KubernetesSubject()}
		if b.Namespace == "" {
			d.ClusterRoleBindings = append(d.ClusterRoleBindings, rbacv1.ClusterRoleBinding{
				TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "ClusterRoleBinding"},
				ObjectMeta: managedMeta(name, "", b.ID), RoleRef: ref, Subjects: subj,
			})
		} else {
			d.RoleBindings = append(d.RoleBindings, rbacv1.RoleBinding{
				TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"},
				ObjectMeta: managedMeta(name, b.Namespace, b.ID), RoleRef: ref, Subjects: subj,
			})
		}
	}
	return d, nil
}

// subjectString renders subjects for drift messages.
func subjectString(s []rbacv1.Subject) string {
	parts := make([]string, 0, len(s))
	for _, x := range s {
		parts = append(parts, x.Kind+":"+x.Name)
	}
	return strings.Join(parts, ",")
}
