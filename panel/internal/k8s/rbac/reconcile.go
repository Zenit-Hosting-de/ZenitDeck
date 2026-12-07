package rbac

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"sort"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Change operations.
const (
	OpCreate   = "create"
	OpUpdate   = "update"
	OpDelete   = "delete"
	OpRecreate = "recreate" // roleRef changed (immutable): delete and create
	OpConflict = "conflict" // an object without the managed label has the name
)

// Change is one difference between the desired and the actual state.
type Change struct {
	Op        string
	Kind      string // ClusterRole, ClusterRoleBinding, RoleBinding
	Namespace string
	Name      string
	Reason    string
	// Err is set when applying failed.
	Err error
}

func (c Change) String() string {
	ns := ""
	if c.Namespace != "" {
		ns = c.Namespace + "/"
	}
	s := fmt.Sprintf("%s %s %s%s", c.Op, c.Kind, ns, c.Name)
	if c.Reason != "" {
		s += ": " + c.Reason
	}
	if c.Err != nil {
		s += " (failed: " + c.Err.Error() + ")"
	}
	return s
}

// managedSelector lists the managed objects only.
var managedSelector = metav1.ListOptions{LabelSelector: ManagedLabel + "=" + ManagedValue}

func isManaged(m metav1.ObjectMeta) bool { return m.Labels[ManagedLabel] == ManagedValue }

// Reconcile compares the desired with the actual state and, if apply is
// set, changes the cluster. It returns the differences (with Err set for
// failed changes) and the joined errors. Objects without the managed label
// are never changed (reported as OpConflict).
func Reconcile(ctx context.Context, c kubernetes.Interface, d Desired, apply bool) ([]Change, error) {
	var changes []Change
	var errs []error
	record := func(ch Change, do func() error) {
		if apply && do != nil && ch.Op != OpConflict {
			if err := do(); err != nil {
				ch.Err = err
				errs = append(errs, fmt.Errorf("%s: %w", ch, err))
			}
		}
		changes = append(changes, ch)
	}

	// ClusterRoles.
	rbac := c.RbacV1()
	for _, want := range d.ClusterRoles {
		got, err := rbac.ClusterRoles().Get(ctx, want.Name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			record(Change{Op: OpCreate, Kind: "ClusterRole", Name: want.Name, Reason: "missing"}, func() error {
				_, err := rbac.ClusterRoles().Create(ctx, &want, metav1.CreateOptions{})
				return err
			})
		case err != nil:
			return changes, fmt.Errorf("get ClusterRole %s: %w", want.Name, err)
		case !isManaged(got.ObjectMeta):
			record(Change{Op: OpConflict, Kind: "ClusterRole", Name: want.Name, Reason: "exists without the managed label"}, nil)
		default:
			upd := got.DeepCopy()
			changed := false
			if !labelsContain(upd.Labels, want.Labels) {
				upd.Labels = mergeLabels(upd.Labels, want.Labels)
				changed = true
			}
			if !reflect.DeepEqual(upd.AggregationRule, want.AggregationRule) {
				upd.AggregationRule = want.AggregationRule
				changed = true
			}
			// Rules of an aggregated role are filled by the controller.
			if want.AggregationRule == nil && !equalRules(upd.Rules, want.Rules) {
				upd.Rules = want.Rules
				changed = true
			}
			if changed {
				record(Change{Op: OpUpdate, Kind: "ClusterRole", Name: want.Name, Reason: "rules or labels differ"}, func() error {
					_, err := rbac.ClusterRoles().Update(ctx, upd, metav1.UpdateOptions{})
					return err
				})
			}
		}
	}

	// ClusterRoleBindings.
	crbs, err := rbac.ClusterRoleBindings().List(ctx, managedSelector)
	if err != nil {
		return changes, fmt.Errorf("list ClusterRoleBindings: %w", err)
	}
	actualCRB := map[string]rbacv1.ClusterRoleBinding{}
	for _, b := range crbs.Items {
		actualCRB[b.Name] = b
	}
	for _, want := range d.ClusterRoleBindings {
		got, ok := actualCRB[want.Name]
		delete(actualCRB, want.Name)
		if !ok {
			record(Change{Op: OpCreate, Kind: "ClusterRoleBinding", Name: want.Name, Reason: "missing"}, func() error {
				_, err := rbac.ClusterRoleBindings().Create(ctx, &want, metav1.CreateOptions{})
				if apierrors.IsAlreadyExists(err) {
					return errors.New("exists without the managed label")
				}
				return err
			})
			continue
		}
		if got.RoleRef != want.RoleRef {
			record(Change{Op: OpRecreate, Kind: "ClusterRoleBinding", Name: want.Name,
				Reason: fmt.Sprintf("roleRef %s, want %s", got.RoleRef.Name, want.RoleRef.Name)}, func() error {
				if err := rbac.ClusterRoleBindings().Delete(ctx, want.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
					return err
				}
				_, err := rbac.ClusterRoleBindings().Create(ctx, &want, metav1.CreateOptions{})
				return err
			})
			continue
		}
		if reason := bindingDiff(got.ObjectMeta, got.Subjects, want.ObjectMeta, want.Subjects); reason != "" {
			upd := got.DeepCopy()
			upd.Subjects = want.Subjects
			upd.Labels = mergeLabels(upd.Labels, want.Labels)
			upd.Annotations = setAnnotation(upd.Annotations, want.Annotations)
			record(Change{Op: OpUpdate, Kind: "ClusterRoleBinding", Name: want.Name, Reason: reason}, func() error {
				_, err := rbac.ClusterRoleBindings().Update(ctx, upd, metav1.UpdateOptions{})
				return err
			})
		}
	}
	for _, name := range sortedKeys(actualCRB) {
		record(Change{Op: OpDelete, Kind: "ClusterRoleBinding", Name: name, Reason: "not desired"}, func() error {
			err := rbac.ClusterRoleBindings().Delete(ctx, name, metav1.DeleteOptions{})
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		})
	}

	// RoleBindings (all namespaces).
	rbs, err := rbac.RoleBindings(metav1.NamespaceAll).List(ctx, managedSelector)
	if err != nil {
		return changes, fmt.Errorf("list RoleBindings: %w", err)
	}
	actualRB := map[string]rbacv1.RoleBinding{}
	for _, b := range rbs.Items {
		actualRB[b.Namespace+"/"+b.Name] = b
	}
	for _, want := range d.RoleBindings {
		key := want.Namespace + "/" + want.Name
		got, ok := actualRB[key]
		delete(actualRB, key)
		cl := rbac.RoleBindings(want.Namespace)
		if !ok {
			record(Change{Op: OpCreate, Kind: "RoleBinding", Namespace: want.Namespace, Name: want.Name, Reason: "missing"}, func() error {
				_, err := cl.Create(ctx, &want, metav1.CreateOptions{})
				if apierrors.IsAlreadyExists(err) {
					return errors.New("exists without the managed label")
				}
				return err
			})
			continue
		}
		if got.RoleRef != want.RoleRef {
			record(Change{Op: OpRecreate, Kind: "RoleBinding", Namespace: want.Namespace, Name: want.Name,
				Reason: fmt.Sprintf("roleRef %s, want %s", got.RoleRef.Name, want.RoleRef.Name)}, func() error {
				if err := cl.Delete(ctx, want.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
					return err
				}
				_, err := cl.Create(ctx, &want, metav1.CreateOptions{})
				return err
			})
			continue
		}
		if reason := bindingDiff(got.ObjectMeta, got.Subjects, want.ObjectMeta, want.Subjects); reason != "" {
			upd := got.DeepCopy()
			upd.Subjects = want.Subjects
			upd.Labels = mergeLabels(upd.Labels, want.Labels)
			upd.Annotations = setAnnotation(upd.Annotations, want.Annotations)
			record(Change{Op: OpUpdate, Kind: "RoleBinding", Namespace: want.Namespace, Name: want.Name, Reason: reason}, func() error {
				_, err := cl.Update(ctx, upd, metav1.UpdateOptions{})
				return err
			})
		}
	}
	for _, key := range sortedKeys(actualRB) {
		b := actualRB[key]
		record(Change{Op: OpDelete, Kind: "RoleBinding", Namespace: b.Namespace, Name: b.Name, Reason: "not desired"}, func() error {
			err := rbac.RoleBindings(b.Namespace).Delete(ctx, b.Name, metav1.DeleteOptions{})
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		})
	}
	return changes, errors.Join(errs...)
}

func bindingDiff(gm metav1.ObjectMeta, gs []rbacv1.Subject, wm metav1.ObjectMeta, ws []rbacv1.Subject) string {
	if !equalSubjects(gs, ws) {
		return fmt.Sprintf("subjects %s, want %s", subjectString(gs), subjectString(ws))
	}
	if gm.Annotations[BindingIDAnnotation] != wm.Annotations[BindingIDAnnotation] {
		return "binding id annotation differs"
	}
	return ""
}

func equalSubjects(a, b []rbacv1.Subject) bool {
	if len(a) != len(b) {
		return false
	}
	norm := func(s rbacv1.Subject) rbacv1.Subject {
		if s.Kind != rbacv1.ServiceAccountKind && s.APIGroup == "" {
			s.APIGroup = rbacv1.GroupName
		}
		return s
	}
	for i := range a {
		if norm(a[i]) != norm(b[i]) {
			return false
		}
	}
	return true
}

func equalRules(a, b []rbacv1.PolicyRule) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}

func labelsContain(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

func mergeLabels(have, want map[string]string) map[string]string {
	out := maps.Clone(have)
	if out == nil {
		out = map[string]string{}
	}
	maps.Copy(out, want)
	return out
}

func setAnnotation(have, want map[string]string) map[string]string {
	out := maps.Clone(have)
	if out == nil {
		out = map[string]string{}
	}
	if v, ok := want[BindingIDAnnotation]; ok {
		out[BindingIDAnnotation] = v
	} else {
		delete(out, BindingIDAnnotation)
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
