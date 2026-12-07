package rbac

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestValidate(t *testing.T) {
	tests := []struct {
		name string
		b    Binding
		ok   bool
	}{
		{"role", Binding{SubjectKind: SubjectRole, Subject: "operator", ClusterRole: "edit"}, true},
		{"user ns", Binding{SubjectKind: SubjectUser, Subject: "alice@example.org", ClusterRole: "admin", Namespace: "team-a"}, true},
		{"system role ok", Binding{SubjectKind: SubjectRole, Subject: "readonly", ClusterRole: "system:aggregate-to-view"}, true},
		{"unknown role", Binding{SubjectKind: SubjectRole, Subject: "root", ClusterRole: "edit"}, false},
		{"bad kind", Binding{SubjectKind: "group", Subject: "admin", ClusterRole: "edit"}, false},
		{"reserved user", Binding{SubjectKind: SubjectUser, Subject: "zenitdeck-panel", ClusterRole: "edit"}, false},
		{"user with colon", Binding{SubjectKind: SubjectUser, Subject: "a:b", ClusterRole: "edit"}, false},
		{"bad cluster role", Binding{SubjectKind: SubjectRole, Subject: "admin", ClusterRole: "Edit"}, false},
		{"slash in cluster role", Binding{SubjectKind: SubjectRole, Subject: "admin", ClusterRole: "a/b"}, false},
		{"bad namespace", Binding{SubjectKind: SubjectRole, Subject: "admin", ClusterRole: "edit", Namespace: "Team_A"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.b.Validate(); (err == nil) != tc.ok {
				t.Fatalf("Validate = %v", err)
			}
		})
	}
}

func TestEffective(t *testing.T) {
	tests := []struct {
		name      string
		overrides []Binding
		want      []string // subject:role@ns
	}{
		{"defaults", nil, []string{"role:admin:cluster-admin@", "role:operator:zenitdeck-operator@", "role:readonly:view@"}},
		{"operator limited to namespace", []Binding{{SubjectKind: SubjectRole, Subject: "operator", ClusterRole: "edit", Namespace: "team-a"}},
			[]string{"role:admin:cluster-admin@", "role:readonly:view@", "role:operator:edit@team-a"}},
		{"user added", []Binding{{SubjectKind: SubjectUser, Subject: "bob", ClusterRole: "admin", Namespace: "dev"}},
			[]string{"role:admin:cluster-admin@", "role:operator:zenitdeck-operator@", "role:readonly:view@", "user:bob:admin@dev"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, b := range Effective(tc.overrides) {
				got = append(got, b.SubjectKind+":"+b.Subject+":"+b.ClusterRole+"@"+b.Namespace)
			}
			if strings.Join(got, " ") != strings.Join(tc.want, " ") {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDesiredState(t *testing.T) {
	id := uuid.New()
	d, err := DesiredState([]Binding{{ID: id, SubjectKind: SubjectUser, Subject: "bob", ClusterRole: "admin", Namespace: "dev"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.ClusterRoleBindings) != 3 || len(d.RoleBindings) != 1 || len(d.ClusterRoles) != 2 {
		t.Fatalf("desired %+v", d)
	}
	rb := d.RoleBindings[0]
	if rb.Name != "zenitdeck:user:bob:admin" || rb.Namespace != "dev" || rb.Labels[ManagedLabel] != ManagedValue ||
		rb.Annotations[BindingIDAnnotation] != id.String() || rb.RoleRef.Kind != "ClusterRole" ||
		rb.Subjects[0].Kind != rbacv1.UserKind || rb.Subjects[0].Name != "zenitdeck:user:bob" {
		t.Errorf("role binding %+v", rb)
	}
	for _, b := range d.ClusterRoleBindings {
		if b.Subjects[0].Kind != rbacv1.GroupKind || !strings.HasPrefix(b.Subjects[0].Name, "zenitdeck:role:") {
			t.Errorf("binding %+v", b)
		}
	}
	op := d.ClusterRoles[0]
	if op.Name != OperatorClusterRole || op.AggregationRule == nil || len(op.AggregationRule.ClusterRoleSelectors) != 2 {
		t.Errorf("operator role %+v", op)
	}
	// The operator may not change RBAC: no rule of the nodes role touches it.
	for _, r := range d.ClusterRoles[1].Rules {
		for _, g := range r.APIGroups {
			if g == rbacv1.GroupName || g == "*" {
				t.Errorf("operator nodes role grants RBAC: %+v", r)
			}
		}
	}
	if _, err := DesiredState([]Binding{{SubjectKind: SubjectRole, Subject: "x", ClusterRole: "edit"}}); err == nil {
		t.Error("invalid override accepted")
	}
	long := Binding{SubjectKind: SubjectRole, Subject: "admin", ClusterRole: strings.Repeat("a", 250)}
	if n := long.ObjectName(); len(n) > 253 {
		t.Errorf("name too long: %d", len(n))
	}
}

func ops(ch []Change) []string {
	var out []string
	for _, c := range ch {
		ns := ""
		if c.Namespace != "" {
			ns = c.Namespace + "/"
		}
		out = append(out, c.Op+" "+c.Kind+" "+ns+c.Name)
	}
	return out
}

func TestReconcile(t *testing.T) {
	ctx := context.Background()
	managed := map[string]string{ManagedLabel: ManagedValue}
	foreign := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "someone-else"},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"}}
	stale := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "zenitdeck:role:operator:edit", Labels: managed},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "edit"},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "zenitdeck:role:operator"}}}
	// Someone added a subject to the admin binding.
	tampered := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "zenitdeck:role:admin:cluster-admin", Labels: managed},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects: []rbacv1.Subject{
			{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "zenitdeck:role:admin"},
			{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "mallory"},
		}}
	// roleRef changed (immutable): must be recreated.
	wrongRef := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "zenitdeck:role:readonly:view", Labels: managed},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "zenitdeck:role:readonly"}}}
	foreignRole := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: OperatorNodesClusterRole}}
	c := fake.NewClientset(foreign, stale, tampered, wrongRef, foreignRole)

	d, err := DesiredState(nil)
	if err != nil {
		t.Fatal(err)
	}
	drift, err := Reconcile(ctx, c, d, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"create ClusterRole zenitdeck-operator",
		"conflict ClusterRole zenitdeck-operator-nodes",
		"update ClusterRoleBinding zenitdeck:role:admin:cluster-admin",
		"create ClusterRoleBinding zenitdeck:role:operator:zenitdeck-operator",
		"recreate ClusterRoleBinding zenitdeck:role:readonly:view",
		"delete ClusterRoleBinding zenitdeck:role:operator:edit",
	}
	if strings.Join(ops(drift), "\n") != strings.Join(want, "\n") {
		t.Fatalf("drift:\n%s\nwant:\n%s", strings.Join(ops(drift), "\n"), strings.Join(want, "\n"))
	}
	// Dry run changed nothing.
	if _, err := c.RbacV1().ClusterRoleBindings().Get(ctx, "zenitdeck:role:operator:edit", metav1.GetOptions{}); err != nil {
		t.Fatal("dry run deleted a binding")
	}

	if _, err := Reconcile(ctx, c, d, true); err != nil {
		t.Fatal(err)
	}
	after, err := Reconcile(ctx, c, d, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := ops(after); len(got) != 1 || got[0] != "conflict ClusterRole zenitdeck-operator-nodes" {
		t.Fatalf("drift after apply: %v", got)
	}
	adm, _ := c.RbacV1().ClusterRoleBindings().Get(ctx, "zenitdeck:role:admin:cluster-admin", metav1.GetOptions{})
	if len(adm.Subjects) != 1 {
		t.Errorf("tampered subjects kept: %+v", adm.Subjects)
	}
	ro, _ := c.RbacV1().ClusterRoleBindings().Get(ctx, "zenitdeck:role:readonly:view", metav1.GetOptions{})
	if ro.RoleRef.Name != "view" {
		t.Errorf("roleRef %s", ro.RoleRef.Name)
	}
	if _, err := c.RbacV1().ClusterRoleBindings().Get(ctx, "someone-else", metav1.GetOptions{}); err != nil {
		t.Error("unmanaged binding deleted")
	}

	// Namespace override: the default operator binding goes, a RoleBinding comes.
	d2, _ := DesiredState([]Binding{{SubjectKind: SubjectRole, Subject: "operator", ClusterRole: "edit", Namespace: "team-a"}})
	ch, err := Reconcile(ctx, c, d2, true)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(ops(ch), "\n")
	if !strings.Contains(got, "create RoleBinding team-a/zenitdeck:role:operator:edit") ||
		!strings.Contains(got, "delete ClusterRoleBinding zenitdeck:role:operator:zenitdeck-operator") {
		t.Fatalf("changes:\n%s", got)
	}
	// Removing the override deletes the RoleBinding again.
	ch, err = Reconcile(ctx, c, d, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(ops(ch), "\n"); !strings.Contains(got, "delete RoleBinding team-a/zenitdeck:role:operator:edit") {
		t.Fatalf("changes:\n%s", got)
	}
}
