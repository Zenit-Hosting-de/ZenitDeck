package importer

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
)

var update = flag.Bool("update", false, "rewrite the golden files")

const testImage = "registry.example.org/zenitdeck/cluster-agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func testParams(mode string) ManifestParams {
	cfg := k8sconfig.Default()
	cfg.ClusterAgentImage = testImage
	return ManifestParams{
		ClusterID: "01938f2e-7c1a-7d3e-9b4f-2a6c8d0e1f23", ClusterName: "prod-eu", Mode: mode,
		Token:    "zdi_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		PanelURL: "https://deck.example.org", AgentEndpoint: "deck.example.org:8443",
		CAFingerprint: "sha256:" + strings.Repeat("ab", 32), Config: cfg,
	}
}

// TestRenderGolden compares the import YAML of both modes with the golden
// files (go test ./internal/k8s/importer -run Golden -update rewrites them).
func TestRenderGolden(t *testing.T) {
	for _, mode := range []string{ModeFull, ModeReadonly} {
		t.Run(mode, func(t *testing.T) {
			got, err := Render(testParams(mode))
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join("testdata", "import-"+mode+".yaml")
			if *update {
				if err := os.MkdirAll("testdata", 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run with -update)", err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("import YAML differs from %s (run with -update after review)\n%s", path, got)
			}
			again, _ := Render(testParams(mode))
			if !bytes.Equal(got, again) {
				t.Error("Render is not deterministic")
			}
		})
	}
}

// docs splits the YAML into documents keyed by kind/name.
func docs(t *testing.T, y []byte) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, d := range strings.Split(string(y), "\n---\n") {
		d = strings.TrimPrefix(d, "---\n")
		var head struct {
			Kind     string
			Metadata struct{ Name string }
		}
		if err := yaml.Unmarshal([]byte(d), &head); err != nil || head.Kind == "" {
			continue
		}
		out[head.Kind+"/"+head.Metadata.Name] = []byte(d)
	}
	return out
}

func TestRenderSemantics(t *testing.T) {
	tests := []struct {
		name        string
		mode        string
		wantRBACMgr bool
	}{
		{"full", ModeFull, true},
		{"readonly", ModeReadonly, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			y, err := Render(testParams(tc.mode))
			if err != nil {
				t.Fatal(err)
			}
			d := docs(t, y)
			for _, k := range []string{"Namespace/zenitdeck-system", "ServiceAccount/zenitdeck-cluster-agent", "Secret/zenitdeck-cluster-agent",
				"Deployment/zenitdeck-cluster-agent", "NetworkPolicy/zenitdeck-cluster-agent", "ClusterRole/" + ClusterRoleReadonly,
				"Role/" + RoleSecret} {
				if d[k] == nil {
					t.Errorf("missing %s", k)
				}
			}
			if (d["ClusterRole/"+ClusterRoleRBACMgr] != nil) != tc.wantRBACMgr {
				t.Errorf("rbac manager role present = %v", !tc.wantRBACMgr)
			}

			// Readonly rules never grant secrets.
			var cr rbacv1.ClusterRole
			if err := yaml.Unmarshal(d["ClusterRole/"+ClusterRoleReadonly], &cr); err != nil {
				t.Fatal(err)
			}
			for _, r := range cr.Rules {
				for _, g := range r.APIGroups {
					if g == "" || g == "*" {
						for _, res := range r.Resources {
							if res == "secrets" || res == "*" {
								t.Errorf("readonly role grants %q in group %q", res, g)
							}
						}
					}
				}
				for _, v := range r.Verbs {
					if v != "get" && v != "list" && v != "watch" {
						t.Errorf("readonly role has verb %q", v)
					}
				}
			}
			// Impersonation of groups is restricted to the ZenitDeck groups.
			var imp rbacv1.ClusterRole
			if err := yaml.Unmarshal(d["ClusterRole/"+ClusterRoleImpersonte], &imp); err != nil {
				t.Fatal(err)
			}
			for _, r := range imp.Rules {
				// Only users and groups: no serviceaccounts, uids or
				// userextras (the agent never sets Impersonate-Uid or
				// Impersonate-Extra-*).
				if !slices.Equal(r.APIGroups, []string{""}) || len(r.Resources) != 1 ||
					(r.Resources[0] != "users" && r.Resources[0] != "groups") ||
					!slices.Equal(r.Verbs, []string{"impersonate"}) {
					t.Errorf("impersonation rule %+v", r)
					continue
				}
				if r.Resources[0] == "groups" {
					for _, n := range r.ResourceNames {
						if !strings.HasPrefix(n, "zenitdeck:") {
							t.Errorf("may impersonate group %q", n)
						}
						// The RBAC manager group is only impersonable in full mode.
						if n == tunnel.RBACManagerGroup && !tc.wantRBACMgr {
							t.Errorf("may impersonate %q in mode %s", n, tc.mode)
						}
					}
					if len(r.ResourceNames) == 0 {
						t.Error("group impersonation without resourceNames")
					}
				}
			}
			// The own Secret only, by name.
			var role rbacv1.Role
			if err := yaml.Unmarshal(d["Role/"+RoleSecret], &role); err != nil {
				t.Fatal(err)
			}
			if len(role.Rules) != 1 || len(role.Rules[0].ResourceNames) != 1 || role.Rules[0].ResourceNames[0] != SecretName {
				t.Errorf("secret role %+v", role.Rules)
			}
			// Least privilege: exactly the verbs cluster-agent/internal/state uses.
			if len(role.Rules) == 1 && (!slices.Equal(role.Rules[0].APIGroups, []string{""}) ||
				!slices.Equal(role.Rules[0].Resources, []string{"secrets"}) ||
				!slices.Equal(role.Rules[0].Verbs, []string{"get", "update"})) {
				t.Errorf("secret role rule %+v, want core secrets [get update]", role.Rules[0])
			}
			// The RBAC manager role is bound to the impersonated group only,
			// never to the ServiceAccount itself.
			if tc.wantRBACMgr {
				var crb rbacv1.ClusterRoleBinding
				if err := yaml.Unmarshal(d["ClusterRoleBinding/"+ClusterRoleRBACMgr], &crb); err != nil {
					t.Fatal(err)
				}
				if crb.RoleRef.Name != ClusterRoleRBACMgr || len(crb.Subjects) != 1 ||
					crb.Subjects[0].Kind != rbacv1.GroupKind || crb.Subjects[0].Name != tunnel.RBACManagerGroup {
					t.Errorf("rbac manager binding %+v", crb)
				}
			}

			// Bootstrap configuration as expected by the cluster agent.
			var sec corev1.Secret
			if err := yaml.Unmarshal(d["Secret/zenitdeck-cluster-agent"], &sec); err != nil {
				t.Fatal(err)
			}
			var boot map[string]any
			if err := json.Unmarshal([]byte(sec.StringData[ConfigKey]), &boot); err != nil {
				t.Fatal(err)
			}
			p := testParams(tc.mode)
			for k, v := range map[string]string{"panel_url": p.PanelURL, "agent_endpoint": p.AgentEndpoint, "ca_fingerprint": p.CAFingerprint,
				"enroll_token": p.Token, "cluster_id": p.ClusterID, "mode": tc.mode} {
				if boot[k] != v {
					t.Errorf("bootstrap %s = %v, want %v", k, boot[k], v)
				}
			}

			// Hardened single replica pinned by digest.
			var dep appsv1.Deployment
			if err := yaml.Unmarshal(d["Deployment/zenitdeck-cluster-agent"], &dep); err != nil {
				t.Fatal(err)
			}
			c := dep.Spec.Template.Spec.Containers[0]
			sc := c.SecurityContext
			if c.Image != testImage || *dep.Spec.Replicas != 1 || dep.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType ||
				!*sc.ReadOnlyRootFilesystem || *sc.AllowPrivilegeEscalation || !*sc.RunAsNonRoot || sc.Capabilities.Drop[0] != "ALL" ||
				sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
				t.Errorf("deployment not hardened: %+v", c)
			}

			// Egress only: DNS, panel ports 443/8443, API server.
			var np networkingv1.NetworkPolicy
			if err := yaml.Unmarshal(d["NetworkPolicy/zenitdeck-cluster-agent"], &np); err != nil {
				t.Fatal(err)
			}
			if len(np.Spec.Ingress) != 0 || len(np.Spec.PolicyTypes) != 2 || len(np.Spec.Egress) != 3 {
				t.Fatalf("network policy %+v", np.Spec)
			}
			var panelPorts []int32
			for _, pp := range np.Spec.Egress[1].Ports {
				panelPorts = append(panelPorts, pp.Port.IntVal)
			}
			if len(panelPorts) != 2 || panelPorts[0] != 443 || panelPorts[1] != 8443 {
				t.Errorf("panel ports %v", panelPorts)
			}
		})
	}
}

func TestRenderErrors(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*ManifestParams)
	}{
		{"no image", func(p *ManifestParams) { p.Config.ClusterAgentImage = "" }},
		{"image by tag", func(p *ManifestParams) { p.Config.ClusterAgentImage = "registry.example.org/agent:latest" }},
		{"bad mode", func(p *ManifestParams) { p.Mode = "admin" }},
		{"bad endpoint", func(p *ManifestParams) { p.AgentEndpoint = "no-port" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := testParams(ModeFull)
			tc.mutate(&p)
			if _, err := Render(p); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestRenderImpersonateUsers(t *testing.T) {
	p := testParams(ModeReadonly)
	p.ImpersonateUsers = []string{"bob", "zenitdeck:user:alice", "alice"}
	y, err := Render(p)
	if err != nil {
		t.Fatal(err)
	}
	d := docs(t, y)
	var imp rbacv1.ClusterRole
	if err := yaml.Unmarshal(d["ClusterRole/"+ClusterRoleImpersonte], &imp); err != nil {
		t.Fatal(err)
	}
	wantUsers := []string{"zenitdeck:user:alice", "zenitdeck:user:bob"}
	var gotUsers []string
	var foundUsers, foundGroups bool
	for _, r := range imp.Rules {
		if slices.Equal(r.Resources, []string{"users"}) {
			foundUsers = true
			gotUsers = r.ResourceNames
		}
		if slices.Equal(r.Resources, []string{"groups"}) {
			foundGroups = true
			if slices.Contains(r.ResourceNames, tunnel.RBACManagerGroup) {
				t.Errorf("readonly mode must not impersonate %s", tunnel.RBACManagerGroup)
			}
		}
	}
	if !foundUsers || !foundGroups || !slices.Equal(gotUsers, wantUsers) {
		t.Fatalf("impersonate rules = %+v, want users resourceNames %v", imp.Rules, wantUsers)
	}
	if again, err := Render(p); err != nil || !bytes.Equal(y, again) {
		t.Fatalf("Render with ImpersonateUsers not deterministic: %v", err)
	}

	// Full mode leaves user impersonation unscoped (RBAC manager uses zenitdeck-panel).
	full := testParams(ModeFull)
	full.ImpersonateUsers = []string{"alice"}
	fullYAML, err := Render(full)
	if err != nil {
		t.Fatal(err)
	}
	var fullImp rbacv1.ClusterRole
	if err := yaml.Unmarshal(docs(t, fullYAML)["ClusterRole/"+ClusterRoleImpersonte], &fullImp); err != nil {
		t.Fatal(err)
	}
	for _, r := range fullImp.Rules {
		if slices.Equal(r.Resources, []string{"users"}) && len(r.ResourceNames) != 0 {
			t.Fatalf("full mode unexpectedly scoped users: %v", r.ResourceNames)
		}
	}

	// Empty and invalid entries are rejected in both modes.
	invalid := [][]string{
		{""},
		{"   "},
		{"alice", ""},
		{"zenitdeck:user:"},
		{"system:admin"},
		{"zenitdeck:user:system:admin"},
		{"zenitdeck:user:zenitdeck:user:alice"},
		{"zenitdeck-panel"},
		{"zenitdeck:user:zenitdeck-panel"},
		{"*"},
		{"alice*"},
		{"-alice"},
		{" alice"},
		{strings.Repeat("a", 65)},
	}
	for _, mode := range []string{ModeReadonly, ModeFull} {
		for _, bad := range invalid {
			bp := testParams(mode)
			bp.ImpersonateUsers = bad
			if _, err := Render(bp); err == nil {
				t.Errorf("mode %s: expected error for ImpersonateUsers %q", mode, bad)
			}
		}
	}
}

func TestTokenFormat(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 20; i++ {
		tok, err := NewToken()
		if err != nil {
			t.Fatal(err)
		}
		if !tokenRe.MatchString(tok) || seen[tok] {
			t.Fatalf("token %q", tok)
		}
		seen[tok] = true
		if len(HashToken(tok)) != 32 {
			t.Fatal("hash length")
		}
	}
	for _, n := range []struct {
		name string
		ok   bool
	}{{"prod-eu", true}, {"a", true}, {"Prod", false}, {"-a", false}, {"a-", false}, {strings.Repeat("a", 64), false}, {"a_b", false}} {
		if (ValidateName(n.name) == nil) != n.ok {
			t.Errorf("ValidateName(%q)", n.name)
		}
	}
}
