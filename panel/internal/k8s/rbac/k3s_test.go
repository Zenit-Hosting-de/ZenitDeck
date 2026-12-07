package rbac_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/k3s"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/importer"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/rbac"
)

// k3sImage can be overridden with ZENITDECK_K3S_IMAGE.
const k3sImage = "rancher/k3s:v1.33.1-k3s1"

func startK3s(t *testing.T) *rest.Config {
	t.Helper()
	if testing.Short() {
		t.Skip("k3s test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	img := k3sImage
	if v := os.Getenv("ZENITDECK_K3S_IMAGE"); v != "" {
		img = v
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	ctr, err := k3s.Run(ctx, img)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Skipf("k3s not available (image pull or start failed): %v", err)
	}
	kc, err := ctr.GetKubeConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := clientcmd.RESTConfigFromKubeConfig(kc)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// apply creates the objects of a multi-document YAML (typed, no server-side apply).
func apply(ctx context.Context, t *testing.T, cs kubernetes.Interface, y []byte) {
	t.Helper()
	dec := scheme.Codecs.UniversalDeserializer()
	for _, doc := range strings.Split(string(y), "\n---\n") {
		if !strings.Contains(doc, "\nkind: ") && !strings.HasPrefix(doc, "kind: ") {
			continue // comments only
		}
		obj, _, err := dec.Decode([]byte(doc), nil, nil)
		if err != nil {
			t.Fatalf("decode: %v\n%s", err, doc)
		}
		switch o := obj.(type) {
		case *corev1.Namespace:
			_, err = cs.CoreV1().Namespaces().Create(ctx, o, metav1.CreateOptions{})
		case *corev1.ServiceAccount:
			_, err = cs.CoreV1().ServiceAccounts(o.Namespace).Create(ctx, o, metav1.CreateOptions{})
		case *corev1.Secret:
			_, err = cs.CoreV1().Secrets(o.Namespace).Create(ctx, o, metav1.CreateOptions{})
		case *rbacv1.ClusterRole:
			_, err = cs.RbacV1().ClusterRoles().Create(ctx, o, metav1.CreateOptions{})
		case *rbacv1.ClusterRoleBinding:
			_, err = cs.RbacV1().ClusterRoleBindings().Create(ctx, o, metav1.CreateOptions{})
		case *rbacv1.Role:
			_, err = cs.RbacV1().Roles(o.Namespace).Create(ctx, o, metav1.CreateOptions{})
		case *rbacv1.RoleBinding:
			_, err = cs.RbacV1().RoleBindings(o.Namespace).Create(ctx, o, metav1.CreateOptions{})
		case *appsv1.Deployment:
			_, err = cs.AppsV1().Deployments(o.Namespace).Create(ctx, o, metav1.CreateOptions{})
		case *networkingv1.NetworkPolicy:
			_, err = cs.NetworkingV1().NetworkPolicies(o.Namespace).Create(ctx, o, metav1.CreateOptions{})
		default:
			err = fmt.Errorf("unexpected kind %T", obj)
		}
		if err != nil {
			t.Fatalf("create %T: %v", obj, err)
		}
	}
}

func impersonated(t *testing.T, base *rest.Config, user string, groups ...string) kubernetes.Interface {
	t.Helper()
	c := rest.CopyConfig(base)
	c.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: groups}
	cs, err := kubernetes.NewForConfig(c)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

// TestK3s applies the import YAML (mode full) to a real API server, then
// reconciles the managed RBAC as the agent would (ServiceAccount
// impersonating zenitdeck:rbac-manager) and checks that the role mapping is
// enforced by Kubernetes. Skipped when the k3s image cannot be pulled.
func TestK3s(t *testing.T) {
	cfg := startK3s(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	admin, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}

	kcfg := k8sconfig.Default()
	kcfg.ClusterAgentImage = "registry.example.org/zenitdeck/cluster-agent@sha256:" + strings.Repeat("ab", 32)
	y, err := importer.Render(importer.ManifestParams{ClusterID: "01938f2e-7c1a-7d3e-9b4f-2a6c8d0e1f23", ClusterName: "k3s", Mode: importer.ModeFull,
		Token: "zdi_" + strings.Repeat("A", 43), PanelURL: "https://deck.example.org", AgentEndpoint: "deck.example.org:8443",
		CAFingerprint: "sha256:" + strings.Repeat("ab", 32), Config: kcfg})
	if err != nil {
		t.Fatal(err)
	}
	apply(ctx, t, admin, y)

	// The agent's ServiceAccount impersonating the RBAC manager group.
	sa := "system:serviceaccount:" + importer.Namespace + ":" + importer.ServiceAccount
	agent := impersonated(t, cfg, sa, "system:serviceaccounts", "system:serviceaccounts:"+importer.Namespace, "system:authenticated")
	if _, err := agent.CoreV1().Secrets("kube-system").List(ctx, metav1.ListOptions{}); err == nil {
		t.Error("agent ServiceAccount can list secrets")
	}
	if _, err := agent.CoreV1().Pods("").List(ctx, metav1.ListOptions{}); err != nil {
		t.Errorf("agent ServiceAccount cannot list pods: %v", err)
	}

	// Reconcile through the agent's rights: SA -> impersonate PanelUser + rbac-manager group.
	mgrCfg := rest.CopyConfig(cfg)
	mgrCfg.Impersonate = rest.ImpersonationConfig{UserName: "zenitdeck:user:zenitdeck-panel", Groups: []string{"zenitdeck:rbac-manager"}}
	// Two-step impersonation is not possible with one client; the
	// group's rights are what the agent obtains, so test them directly.
	mgr, err := kubernetes.NewForConfig(mgrCfg)
	if err != nil {
		t.Fatal(err)
	}
	d, err := rbac.DesiredState([]rbac.Binding{{SubjectKind: rbac.SubjectRole, Subject: "operator", ClusterRole: "edit", Namespace: "team-a"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-a"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if ch, err := rbac.Reconcile(ctx, mgr, d, true); err != nil {
		t.Fatalf("reconcile as rbac manager: %v (%v)", err, ch)
	}
	if ch, err := rbac.Reconcile(ctx, mgr, d, false); err != nil || len(ch) != 0 {
		t.Fatalf("drift after reconcile: %v %v", ch, err)
	}

	// Role mapping enforced by Kubernetes.
	ro := impersonated(t, cfg, "zenitdeck:user:bob", "zenitdeck:role:readonly")
	if _, err := ro.CoreV1().Pods("default").List(ctx, metav1.ListOptions{}); err != nil {
		t.Errorf("readonly cannot list pods: %v", err)
	}
	if _, err := ro.CoreV1().ConfigMaps("default").Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "x"}}, metav1.CreateOptions{}); err == nil {
		t.Error("readonly can create configmaps")
	}
	op := impersonated(t, cfg, "zenitdeck:user:carol", "zenitdeck:role:operator")
	if _, err := op.CoreV1().ConfigMaps("team-a").Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "x"}}, metav1.CreateOptions{}); err != nil {
		t.Errorf("operator cannot write in team-a: %v", err)
	}
	if _, err := op.CoreV1().ConfigMaps("default").Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "x"}}, metav1.CreateOptions{}); err == nil {
		t.Error("operator limited to team-a can write in default")
	}
	if _, err := op.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "escalate"},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"}}, metav1.CreateOptions{}); err == nil {
		t.Error("operator can create cluster role bindings")
	}

	// Default operator role: aggregated edit + node cordon.
	d2, _ := rbac.DesiredState(nil)
	if _, err := rbac.Reconcile(ctx, mgr, d2, true); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		cr, err := admin.RbacV1().ClusterRoles().Get(ctx, rbac.OperatorClusterRole, metav1.GetOptions{})
		if err == nil && len(cr.Rules) > 5 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("zenitdeck-operator not aggregated")
		}
		time.Sleep(500 * time.Millisecond)
	}
	nodes, err := op.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil || len(nodes.Items) == 0 {
		t.Fatalf("operator cannot list nodes: %v", err)
	}
	n := nodes.Items[0]
	n.Spec.Unschedulable = true
	if _, err := op.CoreV1().Nodes().Update(ctx, &n, metav1.UpdateOptions{}); err != nil {
		t.Errorf("operator cannot cordon: %v", err)
	}
	// Unmanaged bindings are left alone.
	if _, err := admin.RbacV1().ClusterRoleBindings().Get(ctx, "cluster-admin", metav1.GetOptions{}); err != nil {
		t.Errorf("built-in binding touched: %v", err)
	}
}
