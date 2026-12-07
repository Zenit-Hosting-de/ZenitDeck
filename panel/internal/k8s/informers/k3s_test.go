package informers_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/k3s"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/informers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
)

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

// directClients talks to the API server directly; user clients impersonate
// like the cluster agent does (user zenitdeck:user:<name>, groups
// zenitdeck:role:<role>).
type directClients struct{ admin *rest.Config }

func (d directClients) Dynamic(uuid.UUID) (dynamic.Interface, error) {
	return dynamic.NewForConfig(d.admin)
}
func (d directClients) Discovery(uuid.UUID) (discovery.DiscoveryInterface, error) {
	return discovery.NewDiscoveryClientForConfig(d.admin)
}

func (d directClients) UserREST(_ uuid.UUID, u informers.User) (*rest.Config, error) {
	id, err := tunnel.UserIdentity(u.Name, u.Roles)
	if err != nil {
		return nil, err
	}
	c := rest.CopyConfig(d.admin)
	c.Impersonate = rest.ImpersonationConfig{UserName: id.User, Groups: id.Groups}
	return c, nil
}

func (d directClients) UserKube(id uuid.UUID, u informers.User) (kubernetes.Interface, error) {
	c, err := d.UserREST(id, u)
	if err != nil {
		return nil, err
	}
	return kubernetes.NewForConfig(c)
}

func (d directClients) UserDynamic(id uuid.UUID, u informers.User) (dynamic.Interface, error) {
	c, err := d.UserREST(id, u)
	if err != nil {
		return nil, err
	}
	return dynamic.NewForConfig(c)
}

func TestK3sInformersAccessAndDiscovery(t *testing.T) {
	cfg := startK3s(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	admin := kubernetes.NewForConfigOrDie(cfg)
	for _, ns := range []string{"team", "other"} {
		if _, err := admin.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	// rita (readonly) may view namespace "team" only.
	if _, err := admin.RbacV1().RoleBindings("team").Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "rita-view"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "view"},
		Subjects:   []rbacv1.Subject{{Kind: "User", APIGroup: "rbac.authorization.k8s.io", Name: tunnel.UserPrefix + "rita"}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	dc := directClients{admin: cfg}
	icfg := informers.DefaultConfig()
	icfg.SyncTimeout = k8sconfig.D(time.Minute)
	cluster := uuid.New()

	// Discovery includes core and CRD groups.
	d := informers.NewDiscovery(icfg, dc)
	if _, err := d.Resolve(ctx, cluster, schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ResolveKind(ctx, cluster, schema.GroupVersionKind{Group: "helm.cattle.io", Version: "v1", Kind: "HelmChart"}); err != nil {
		t.Fatalf("k3s CRD not discovered: %v", err)
	}

	// Access reviews are answered by the API server's RBAC for the
	// impersonated user.
	ac := informers.NewAccessChecker(icfg, dc)
	rita := informers.User{Name: "rita", Roles: []string{"readonly"}}
	cm := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	tests := []struct {
		name  string
		ns    string
		gvr   schema.GroupVersionResource
		verbs []string
		ok    bool
	}{
		{"configmaps in team", "team", cm, []string{"list", "watch"}, true},
		{"configmaps in other", "other", cm, []string{"list"}, false},
		{"all namespaces", "", cm, []string{"list"}, false},
		{"secrets in team", "team", informers.SecretsGVR, []string{"list"}, false},
		{"delete in team", "team", cm, []string{"delete"}, false},
	}
	for _, tc := range tests {
		err := ac.CheckAll(ctx, informers.AccessRequest{ClusterID: cluster, User: rita, GVR: tc.gvr, Namespace: tc.ns}, tc.verbs...)
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, informers.ErrAccessDenied)) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}

	// Shared cache with a real watch.
	m, err := informers.NewManager(icfg, dc, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown()
	sub, err := m.Subscribe(ctx, cluster, cm, informers.Filter{Namespace: "team"})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if _, err := admin.CoreV1().ConfigMaps("team").Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "live"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.CoreV1().ConfigMaps("other").Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "elsewhere"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case ev := <-sub.Events():
			if ev.Object.GetNamespace() != "team" {
				t.Fatalf("event from another namespace: %s/%s", ev.Object.GetNamespace(), ev.Object.GetName())
			}
			if ev.Type == informers.Added && ev.Object.GetName() == "live" {
				return
			}
		case <-sub.Done():
			t.Fatal(sub.Err())
		case <-ctx.Done():
			t.Fatal("no event for the new ConfigMap")
		}
	}
}
