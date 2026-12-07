package k8sprov

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

var update = flag.Bool("update", false, "update golden files")

func fullServerConfig(distro string) *agentv1.KubernetesNodeConfig {
	c := &agentv1.KubernetesNodeConfig{
		NodeName:       "cp-1",
		NodeIp:         []string{"10.0.0.11", "fd00::11"},
		NodeExternalIp: []string{"203.0.113.11"},
		ClusterCidr:    []string{"10.42.0.0/16", "fd42::/56"},
		ServiceCidr:    []string{"10.43.0.0/16"},
		ClusterDns:     []string{"10.43.0.10"},
		TlsSan:         []string{"k8s.example.org", "203.0.113.10"},
		NodeLabels:     map[string]string{"zenitdeck.io/pool": "blue", "topology.kubernetes.io/zone": "fsn1"},
		NodeTaints: []*agentv1.KubernetesTaint{
			{Key: "node-role.kubernetes.io/control-plane", Effect: agentv1.KubernetesTaintEffect_KUBERNETES_TAINT_EFFECT_NO_SCHEDULE},
			{Key: "dedicated", Value: "infra", Effect: agentv1.KubernetesTaintEffect_KUBERNETES_TAINT_EFFECT_PREFER_NO_SCHEDULE},
		},
		Etcd: &agentv1.KubernetesEtcdConfig{
			SnapshotScheduleCron: "0 */6 * * *", SnapshotRetention: 10,
			S3: &agentv1.KubernetesS3Config{Endpoint: "s3.example.org:9000", Bucket: "etcd-backups", Folder: "prod/cp",
				Region: "eu-central-1", AccessKey: "AKIAEXAMPLE", SecretKey: "s3cr3t/Key+x"},
		},
	}
	if distro == DistroK3s {
		c.FlannelBackend = "wireguard-native"
		c.Disable = []string{"traefik", "servicelb"}
		c.SecretsEncryption = true
	} else {
		c.Cni = "cilium"
		c.Disable = []string{"rke2-ingress-nginx"}
	}
	return c
}

func TestRenderConfigGolden(t *testing.T) {
	tests := []struct {
		name   string
		distro string
		role   string
		params NodeParams
	}{
		{"k3s-server-init", DistroK3s, RoleServer, NodeParams{ClusterInit: true, Config: fullServerConfig(DistroK3s)}},
		{"k3s-server-join", DistroK3s, RoleServer, NodeParams{ServerURL: "https://10.0.0.11:6443", Token: "K10abc::server:def",
			Config: &agentv1.KubernetesNodeConfig{NodeName: "cp-2", Cni: "none", Disable: []string{"traefik"}}}},
		{"k3s-agent", DistroK3s, RoleAgent, NodeParams{ServerURL: "https://k8s.example.org:6443", Token: "K10abc::server:def",
			Config: &agentv1.KubernetesNodeConfig{NodeName: "worker-1", NodeIp: []string{"10.0.0.21"},
				NodeLabels: map[string]string{"node.kubernetes.io/role": "worker"}}}},
		{"k3s-minimal", DistroK3s, RoleServer, NodeParams{ClusterInit: true}},
		{"rke2-server-init", DistroRKE2, RoleServer, NodeParams{ClusterInit: true, Token: "my-shared-token", Config: fullServerConfig(DistroRKE2)}},
		{"rke2-server-join", DistroRKE2, RoleServer, NodeParams{ServerURL: "https://10.0.0.11:9345", Token: "K10abc::server:def",
			Config: &agentv1.KubernetesNodeConfig{NodeName: "cp-2", Etcd: &agentv1.KubernetesEtcdConfig{DisableSnapshots: true}}}},
		{"rke2-agent", DistroRKE2, RoleAgent, NodeParams{ServerURL: "https://10.0.0.11:9345", Token: "K10abc::server:def",
			Config: &agentv1.KubernetesNodeConfig{NodeTaints: []*agentv1.KubernetesTaint{
				{Key: "gpu", Value: "true", Effect: agentv1.KubernetesTaintEffect_KUBERNETES_TAINT_EFFECT_NO_EXECUTE}}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RenderConfig(tt.distro, tt.role, tt.params)
			// Rendering is deterministic (labels are sorted).
			for i := 0; i < 5; i++ {
				if again := RenderConfig(tt.distro, tt.role, tt.params); string(again) != string(got) {
					t.Fatal("rendering is not deterministic")
				}
			}
			golden(t, filepath.Join("testdata", "config-"+tt.name+".yaml"), got)
		})
	}
}

func TestRenderUnitGolden(t *testing.T) {
	for _, distro := range []string{DistroK3s, DistroRKE2} {
		for _, role := range []string{RoleServer, RoleAgent} {
			t.Run(distro+"-"+role, func(t *testing.T) {
				golden(t, filepath.Join("testdata", "unit-"+distro+"-"+role+".service"),
					RenderUnit(distro, role, "/usr/local/bin/"+distro))
			})
		}
	}
}

func golden(t *testing.T, file string, got []byte) {
	t.Helper()
	if *update {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("%v (run go test -update)", err)
	}
	if string(want) != string(got) {
		t.Errorf("%s differs:\n--- got\n%s\n--- want\n%s", file, got, want)
	}
}

func TestYAMLQuote(t *testing.T) {
	tests := []struct{ in, want string }{
		{"plain", `"plain"`},
		{`a"b`, `"a\"b"`},
		{`back\slash`, `"back\\slash"`},
		{"line\nbreak: x", `"line\x0abreak: x"`},
		{"tab\there", `"tab\x09here"`},
		{"nel\u0085", `"nel\u0085"`},
		{"ls\u2028", `"ls\u2028"`},
		{"# comment", `"# comment"`},
	}
	for _, tt := range tests {
		if got := yamlQuote(tt.in); got != tt.want {
			t.Errorf("yamlQuote(%q) = %s, want %s", tt.in, got, tt.want)
		}
	}
}

// Even unvalidated hostile input cannot add keys to the document: every
// value stays on its own line inside a quoted scalar.
func TestRenderConfigNoStructureInjection(t *testing.T) {
	hostile := "x\"\ncluster-init: true\n# "
	out := string(RenderConfig(DistroK3s, RoleAgent, NodeParams{ServerURL: hostile, Token: hostile,
		Config: &agentv1.KubernetesNodeConfig{NodeName: hostile, NodeLabels: map[string]string{hostile: hostile}}}))
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "cluster-init") {
			t.Fatalf("injected key in:\n%s", out)
		}
	}
	if n := strings.Count(out, "\n"); n != 6 {
		t.Errorf("unexpected line count %d:\n%s", n, out)
	}
}
