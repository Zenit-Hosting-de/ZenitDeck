package k8sprov

import (
	"strings"
	"testing"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

const (
	k3s  = agentv1.KubernetesDistribution_KUBERNETES_DISTRIBUTION_K3S
	rke2 = agentv1.KubernetesDistribution_KUBERNETES_DISTRIBUTION_RKE2
)

func TestParseVersion(t *testing.T) {
	tests := []struct {
		distro, in string
		ok         bool
	}{
		{DistroK3s, "v1.31.4+k3s1", true},
		{DistroK3s, "v1.31.4+k3s12", true},
		{DistroRKE2, "v1.31.4+rke2r1", true},
		{DistroK3s, "v1.31.4+rke2r1", false},
		{DistroRKE2, "v1.31.4+k3s1", false},
		{DistroK3s, "1.31.4+k3s1", false},
		{DistroK3s, "v1.31.4-rc1+k3s1", false},
		{DistroK3s, "v1.31.4+k3s1; rm -rf /", false},
		{DistroK3s, "v1.31.4+k3s1\n", false},
		{DistroK3s, "v1.31+k3s1", false},
		{DistroK3s, "", false},
		{"kubeadm", "v1.31.4", false},
	}
	for _, tt := range tests {
		_, err := ParseVersion(tt.distro, tt.in)
		if (err == nil) != tt.ok {
			t.Errorf("ParseVersion(%s, %q) err = %v, want ok=%v", tt.distro, tt.in, err, tt.ok)
		}
	}
	a, _ := ParseVersion(DistroK3s, "v1.31.4+k3s1")
	b, _ := ParseVersion(DistroK3s, "v1.31.4+k3s2")
	c, _ := ParseVersion(DistroK3s, "v1.32.0+k3s1")
	if a.Compare(b) != -1 || c.Compare(b) != 1 || a.Compare(Version{Major: 1, Minor: 31, Patch: 4, Rev: 1}) != 0 {
		t.Error("Compare")
	}
}

func TestValidateNodeLabelsAndTaints(t *testing.T) {
	labels := []struct {
		k, v string
		ok   bool
	}{
		{"zenitdeck.io/pool", "blue", true},
		{"pool", "", true},
		{"topology.kubernetes.io/zone", "fsn1", true},
		{"node.kubernetes.io/role", "worker", true},
		{"kubelet.kubernetes.io/x", "y", true},
		{"node-role.kubernetes.io/master", "true", false},
		{"kubernetes.io/foo", "x", false},
		{"x.k8s.io/foo", "x", false},
		{"pool", "blue\nnode-label: evil", false},
		{"pool\n- evil=1", "x", false},
		{"pool", "a b", false},
		{"pool", `a"b`, false},
		{"pool", "$(reboot)", false},
		{"pool", strings.Repeat("a", 64), false},
		{"Upper.Case/x", "y", false},
		{"/x", "y", false},
		{"a/b/c", "y", false},
		{"pool=x", "y", false},
		{"", "y", false},
	}
	for _, tt := range labels {
		if err := ValidateNodeLabel(tt.k, tt.v); (err == nil) != tt.ok {
			t.Errorf("ValidateNodeLabel(%q, %q) = %v, want ok=%v", tt.k, tt.v, err, tt.ok)
		}
	}
	ns := agentv1.KubernetesTaintEffect_KUBERNETES_TAINT_EFFECT_NO_SCHEDULE
	taints := []struct {
		t  *agentv1.KubernetesTaint
		ok bool
	}{
		{&agentv1.KubernetesTaint{Key: "dedicated", Value: "infra", Effect: ns}, true},
		{&agentv1.KubernetesTaint{Key: "node-role.kubernetes.io/control-plane", Effect: ns}, true},
		{&agentv1.KubernetesTaint{Key: "dedicated", Value: "infra"}, false},
		{&agentv1.KubernetesTaint{Key: "dedicated:NoExecute", Effect: ns}, false},
		{&agentv1.KubernetesTaint{Key: "dedicated", Value: "x:NoExecute", Effect: ns}, false},
		{&agentv1.KubernetesTaint{Key: "a", Value: "b\"\ntoken: x", Effect: ns}, false},
		{&agentv1.KubernetesTaint{Key: "a b", Effect: ns}, false},
	}
	for _, tt := range taints {
		if err := ValidateTaint(tt.t); (err == nil) != tt.ok {
			t.Errorf("ValidateTaint(%v) = %v, want ok=%v", tt.t, err, tt.ok)
		}
	}
}

func TestValidateSANAndURL(t *testing.T) {
	sans := []struct {
		s  string
		ok bool
	}{
		{"k8s.example.org", true}, {"10.0.0.1", true}, {"fd00::1", true}, {"localhost", true},
		{"*.example.org", false}, {"K8S.example.org", false}, {"a b", false}, {"x\n- y", false},
		{"fe80::1%eth0", false}, {"-bad.example.org", false}, {"", false}, {"ex'ample.org", false},
	}
	for _, tt := range sans {
		if err := ValidateSAN(tt.s); (err == nil) != tt.ok {
			t.Errorf("ValidateSAN(%q) = %v, want ok=%v", tt.s, err, tt.ok)
		}
	}
	urls := []struct {
		s  string
		ok bool
	}{
		{"https://10.0.0.1:6443", true}, {"https://k8s.example.org:9345", true}, {"https://[fd00::1]:6443", true},
		{"https://10.0.0.1:6443/", true},
		{"http://10.0.0.1:6443", false}, {"https://10.0.0.1", false}, {"https://u:p@10.0.0.1:6443", false},
		{"https://10.0.0.1:6443/x", false}, {"https://10.0.0.1:6443?x=1", false}, {"https://10.0.0.1:99999", false},
		{"https://ex ample:6443", false}, {"https://10.0.0.1:6443\nevil", false}, {"", false},
	}
	for _, tt := range urls {
		if err := ValidateServerURL(tt.s); (err == nil) != tt.ok {
			t.Errorf("ValidateServerURL(%q) = %v, want ok=%v", tt.s, err, tt.ok)
		}
	}
	tokens := []struct {
		s  string
		ok bool
	}{
		{"K10" + strings.Repeat("a", 64) + "::server:" + strings.Repeat("b", 32), true},
		{"my-shared-token", true}, {"", false}, {"a b", false}, {"a\nb", false}, {`a"b`, false},
		{"$(id)", false}, {strings.Repeat("a", 513), false},
	}
	for _, tt := range tokens {
		if err := ValidateToken(tt.s); (err == nil) != tt.ok {
			t.Errorf("ValidateToken(%q) = %v, want ok=%v", tt.s, err, tt.ok)
		}
	}
}

func srvAction(in *agentv1.KubernetesInstallServer) *agentv1.KubernetesAction {
	return &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_InstallServer{InstallServer: in}}
}

func TestValidateAction(t *testing.T) {
	cfg := DefaultConfig()
	restricted := DefaultConfig()
	restricted.K3s.AllowedVersions = []string{"v1.31.", "v1.30.5+k3s1"}
	tok := "K10abc::server:def"
	s3 := &agentv1.KubernetesS3Config{Endpoint: "s3.example.org", Bucket: "etcd", AccessKey: "AK", SecretKey: "SK"}
	tests := []struct {
		name    string
		cfg     *Config
		a       *agentv1.KubernetesAction
		wantErr string
	}{
		{"nil op", &cfg, &agentv1.KubernetesAction{}, "without operation"},
		{"server init", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+k3s1", ClusterInit: true,
			Config: fullServerConfig(DistroK3s)}), ""},
		{"rke2 server init", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: rke2, Version: "v1.31.4+rke2r1", ClusterInit: true,
			Config: fullServerConfig(DistroRKE2)}), ""},
		{"no distribution", &cfg, srvAction(&agentv1.KubernetesInstallServer{Version: "v1.31.4+k3s1", ClusterInit: true}), "distribution"},
		{"bad version", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "latest", ClusterInit: true}), "invalid k3s version"},
		{"wrong distro version", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+rke2r1", ClusterInit: true}), "invalid"},
		{"version allowed prefix", &restricted, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.9+k3s2", ClusterInit: true}), ""},
		{"version allowed exact", &restricted, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.30.5+k3s1", ClusterInit: true}), ""},
		{"version not allowed", &restricted, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.30.6+k3s1", ClusterInit: true}), "not allowed"},
		{"join without token", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+k3s1", ServerUrl: "https://10.0.0.1:6443"}), "token"},
		{"join without url", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+k3s1", Token: tok}), "server_url"},
		{"init with url", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+k3s1", ClusterInit: true,
			ServerUrl: "https://10.0.0.1:6443"}), "server_url must be empty"},
		{"tls san injection", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+k3s1", ClusterInit: true,
			Config: &agentv1.KubernetesNodeConfig{TlsSan: []string{"ok.example.org\"\ncluster-init: false"}}}), "tls_san"},
		{"label injection", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+k3s1", ClusterInit: true,
			Config: &agentv1.KubernetesNodeConfig{NodeLabels: map[string]string{"a": "b\ntoken: stolen"}}}), "node_labels"},
		{"taint injection", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+k3s1", ClusterInit: true,
			Config: &agentv1.KubernetesNodeConfig{NodeTaints: []*agentv1.KubernetesTaint{{Key: "x", Value: "--kubelet-arg=evil",
				Effect: agentv1.KubernetesTaintEffect_KUBERNETES_TAINT_EFFECT_NO_SCHEDULE}}}}), "node_taints"},
		{"node name", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+k3s1", ClusterInit: true,
			Config: &agentv1.KubernetesNodeConfig{NodeName: "Node_1"}}), "node_name"},
		{"disable not allowed", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+k3s1", ClusterInit: true,
			Config: &agentv1.KubernetesNodeConfig{Disable: []string{"rke2-ingress-nginx"}}}), "disable"},
		{"cni not allowed k3s", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+k3s1", ClusterInit: true,
			Config: &agentv1.KubernetesNodeConfig{Cni: "cilium"}}), "cni"},
		{"flannel backend on rke2", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: rke2, Version: "v1.31.4+rke2r1", ClusterInit: true,
			Config: &agentv1.KubernetesNodeConfig{FlannelBackend: "vxlan"}}), "flannel_backend"},
		{"cidr host bits", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+k3s1", ClusterInit: true,
			Config: &agentv1.KubernetesNodeConfig{ClusterCidr: []string{"10.42.0.1/16"}}}), "cluster_cidr"},
		{"two v4 cidrs", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+k3s1", ClusterInit: true,
			Config: &agentv1.KubernetesNodeConfig{ServiceCidr: []string{"10.42.0.0/16", "10.43.0.0/16"}}}), "family"},
		{"cron injection", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+k3s1", ClusterInit: true,
			Config: &agentv1.KubernetesNodeConfig{Etcd: &agentv1.KubernetesEtcdConfig{SnapshotScheduleCron: "0 * * * *\"\nx: y"}}}), "cron"},
		{"s3 scheme", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+k3s1", ClusterInit: true,
			Config: &agentv1.KubernetesNodeConfig{Etcd: &agentv1.KubernetesEtcdConfig{S3: &agentv1.KubernetesS3Config{Endpoint: "https://s3", Bucket: "etcd"}}}}), "endpoint"},
		{"s3 ipv6 zone bare", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+k3s1", ClusterInit: true,
			Config: &agentv1.KubernetesNodeConfig{Etcd: &agentv1.KubernetesEtcdConfig{S3: &agentv1.KubernetesS3Config{Endpoint: "fe80::1%eth0", Bucket: "etcd"}}}}), "zone"},
		{"s3 ipv6 zone with port", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+k3s1", ClusterInit: true,
			Config: &agentv1.KubernetesNodeConfig{Etcd: &agentv1.KubernetesEtcdConfig{S3: &agentv1.KubernetesS3Config{Endpoint: "[fe80::1%eth0]:9000", Bucket: "etcd"}}}}), "zone"},
		{"s3 ipv6 without zone ok", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+k3s1", ClusterInit: true,
			Config: &agentv1.KubernetesNodeConfig{Etcd: &agentv1.KubernetesEtcdConfig{S3: &agentv1.KubernetesS3Config{Endpoint: "[fd00::1]:9000", Bucket: "etcd"}}}}), ""},
		{"s3 secret with newline", &cfg, srvAction(&agentv1.KubernetesInstallServer{Distribution: k3s, Version: "v1.31.4+k3s1", ClusterInit: true,
			Config: &agentv1.KubernetesNodeConfig{Etcd: &agentv1.KubernetesEtcdConfig{S3: &agentv1.KubernetesS3Config{Endpoint: "s3", Bucket: "etcd",
				AccessKey: "a", SecretKey: "b\nc"}}}}), "secret_key"},
		{"agent ok", &cfg, &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_InstallAgent{InstallAgent: &agentv1.KubernetesInstallAgent{
			Distribution: k3s, Version: "v1.31.4+k3s1", ServerUrl: "https://10.0.0.1:6443", Token: tok}}}, ""},
		{"agent server-only", &cfg, &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_InstallAgent{InstallAgent: &agentv1.KubernetesInstallAgent{
			Distribution: k3s, Version: "v1.31.4+k3s1", ServerUrl: "https://10.0.0.1:6443", Token: tok,
			Config: &agentv1.KubernetesNodeConfig{TlsSan: []string{"x.example.org"}}}}}, "server-only"},
		{"snapshot name", &cfg, &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_EtcdSnapshot{EtcdSnapshot: &agentv1.KubernetesEtcdSnapshot{
			Distribution: k3s, Name: "../x"}}}, "snapshot name"},
		{"snapshot s3", &cfg, &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_EtcdSnapshot{EtcdSnapshot: &agentv1.KubernetesEtcdSnapshot{
			Distribution: k3s, Name: "manual", S3: s3}}}, ""},
		{"restore traversal", &cfg, &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_EtcdRestore{EtcdRestore: &agentv1.KubernetesEtcdRestore{
			Distribution: k3s, Mode: agentv1.KubernetesRestoreMode_KUBERNETES_RESTORE_MODE_RESTORE, Snapshot: "../../etc/shadow"}}}, "snapshot"},
		{"restore no mode", &cfg, &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_EtcdRestore{EtcdRestore: &agentv1.KubernetesEtcdRestore{
			Distribution: k3s, Snapshot: "x"}}}, "mode"},
		{"rejoin with snapshot", &cfg, &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_EtcdRestore{EtcdRestore: &agentv1.KubernetesEtcdRestore{
			Distribution: k3s, Mode: agentv1.KubernetesRestoreMode_KUBERNETES_RESTORE_MODE_REJOIN, Snapshot: "x"}}}, "REJOIN"},
		{"manifest too large", &cfg, &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_ApplyBootstrapManifest{ApplyBootstrapManifest: &agentv1.KubernetesApplyBootstrapManifest{
			Distribution: k3s, Yaml: make([]byte, cfg.MaxManifestBytes+1)}}}, "too large"},
		{"manifest binary", &cfg, &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_ApplyBootstrapManifest{ApplyBootstrapManifest: &agentv1.KubernetesApplyBootstrapManifest{
			Distribution: k3s, Yaml: []byte{0xff, 0x00}}}}, "UTF-8"},
		{"manifest ok", &cfg, &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_ApplyBootstrapManifest{ApplyBootstrapManifest: &agentv1.KubernetesApplyBootstrapManifest{
			Distribution: rke2, Yaml: []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: zenitdeck\n")}}}, ""},
		{"preflight port range", &cfg, &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_Preflight{Preflight: &agentv1.KubernetesPreflight{
			Distribution: k3s, Role: agentv1.KubernetesNodeRole_KUBERNETES_NODE_ROLE_SERVER,
			Ports: []*agentv1.KubernetesPort{{Port: 1, To: 65535, Protocol: agentv1.KubernetesPortProtocol_KUBERNETES_PORT_PROTOCOL_TCP}}}}}, "invalid port"},
		{"preflight no role", &cfg, &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_Preflight{Preflight: &agentv1.KubernetesPreflight{
			Distribution: k3s}}}, "role"},
		{"service control", &cfg, &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_ServiceControl{ServiceControl: &agentv1.KubernetesServiceControl{
			Distribution: k3s}}}, "operation"},
		{"upgrade", &cfg, &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_Upgrade{Upgrade: &agentv1.KubernetesUpgrade{
			Distribution: rke2, Version: "v1.32.1+rke2r1"}}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateAction(tt.cfg, tt.a)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestValidationErrorsDoNotLeakSecrets(t *testing.T) {
	cfg := DefaultConfig()
	secret := "SuperSecretToken\"withquote"
	a := &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_InstallAgent{InstallAgent: &agentv1.KubernetesInstallAgent{
		Distribution: k3s, Version: "v1.31.4+k3s1", ServerUrl: "https://10.0.0.1:6443", Token: secret}}}
	err := ValidateAction(&cfg, a)
	if err == nil || strings.Contains(err.Error(), "SuperSecret") {
		t.Fatalf("err = %v", err)
	}
	if got := Redact("x "+secret+" y", Secrets(a)); strings.Contains(got, "SuperSecret") {
		t.Fatalf("Redact = %q", got)
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		mod     func(c *Config)
		wantErr string
	}{
		{"default", func(*Config) {}, ""},
		{"http base", func(c *Config) { c.K3s.ArtifactBaseURL = "http://mirror/{version}" }, "https"},
		{"no placeholder", func(c *Config) { c.RKE2.ArtifactBaseURL = "https://mirror/rke2" }, "{version}"},
		{"bad allowed", func(c *Config) { c.K3s.AllowedVersions = []string{"latest"} }, "allowed_versions"},
		{"bad pin", func(c *Config) { c.K3s.PinnedSHA256 = map[string]string{"v1.31.4+k3s1/k3s": "xyz"} }, "pinned_sha256"},
		{"data dir outside", func(c *Config) { c.K3s.DataDir = "/var/lib" }, "data_dir"},
		{"remove root", func(c *Config) { c.RKE2.RemovePaths = []string{"/"} }, "remove_paths"},
		{"remove etc", func(c *Config) { c.RKE2.RemovePaths = []string{"/etc/rancher"} }, "remove_paths"},
		{"remove prefix trick", func(c *Config) { c.RKE2.RemovePaths = []string{"/var/lib/kubeletx"} }, "remove_paths"},
		{"bad iface", func(c *Config) { c.CleanupInterfaces = []string{"eth0;x"} }, "cleanup_interfaces"},
		{"manifest limit", func(c *Config) { c.MaxManifestBytes = MaxManifestBytesLimit + 1 }, "max_manifest_bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
			tt.mod(&c)
			err := c.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}
