package k8sprov

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/descriptorpb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

const (
	k3sV1 = "v1.31.4+k3s1"
	k3sV2 = "v1.32.0+k3s1"
	token = "K10deadbeef::server:verysecretpassword"
)

type progressLog []string

func (p *progressLog) fn(msg string, _ uint32) { *p = append(*p, msg) }

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestInstallK3sServerFlow(t *testing.T) {
	ctx := context.Background()
	m, r, dl := testManager(t)
	root := m.Sys.Root
	bin := []byte("#fake k3s " + k3sV1)
	dl.release(t, &m.Cfg, DistroK3s, k3sV1, "amd64", bin, []byte("images"))

	var prog progressLog
	req := InstallRequest{Distro: DistroK3s, Role: RoleServer, Version: k3sV1, Airgap: true,
		Params: NodeParams{ServerURL: "https://10.0.0.1:6443", Token: token,
			Config: &agentv1.KubernetesNodeConfig{NodeName: "cp-2"}}}
	res, err := m.Install(ctx, req, prog.fn)
	if err != nil {
		t.Fatal(err)
	}
	if !res.GetChanged() || res.GetUnit() != "k3s.service" || res.GetUnitState() != "active" || res.GetBinarySha256() != sum(bin) {
		t.Errorf("result = %v", res)
	}
	// URLs: checksum file first, then artifact and images, version path-escaped.
	wantURLs := []string{
		"https://github.com/k3s-io/k3s/releases/download/v1.31.4%2Bk3s1/sha256sum-amd64.txt",
		"https://github.com/k3s-io/k3s/releases/download/v1.31.4%2Bk3s1/k3s",
		"https://github.com/k3s-io/k3s/releases/download/v1.31.4%2Bk3s1/k3s-airgap-images-amd64.tar.zst",
	}
	if strings.Join(dl.got, "\n") != strings.Join(wantURLs, "\n") {
		t.Errorf("downloads = %v", dl.got)
	}
	if got := readFile(t, filepath.Join(root, "usr/local/bin/k3s")); got != string(bin) {
		t.Errorf("binary = %q", got)
	}
	fi, _ := os.Stat(filepath.Join(root, "usr/local/bin/k3s"))
	if fi.Mode().Perm() != 0o755 {
		t.Errorf("binary mode = %v", fi.Mode())
	}
	if got := readFile(t, filepath.Join(root, "var/lib/rancher/k3s/agent/images/k3s-airgap-images-amd64.tar.zst")); got != "images" {
		t.Errorf("images = %q", got)
	}
	cfgPath := filepath.Join(root, "etc/rancher/k3s/config.yaml")
	if got := readFile(t, cfgPath); got != string(RenderConfig(DistroK3s, RoleServer, req.Params)) {
		t.Errorf("config = %q", got)
	}
	if fi, _ := os.Stat(cfgPath); fi.Mode().Perm() != 0o600 {
		t.Errorf("config mode = %v", fi.Mode())
	}
	if !strings.Contains(readFile(t, filepath.Join(root, "etc/systemd/system/k3s.service")), "ExecStart=/usr/local/bin/k3s server") {
		t.Error("unit not written")
	}
	for _, want := range []string{"/usr/bin/systemctl daemon-reload", "/usr/bin/systemctl enable k3s.service", "/usr/bin/systemctl restart k3s.service"} {
		if !r.has(want) {
			t.Errorf("missing command %q in %v", want, r.lines())
		}
	}
	// The token never appears in progress messages or command lines.
	for _, p := range prog {
		if strings.Contains(p, "verysecret") {
			t.Errorf("progress leaks token: %q", p)
		}
	}
	for _, l := range r.lines() {
		if strings.Contains(l, "verysecret") {
			t.Errorf("command line leaks token: %q", l)
		}
	}
	// No leftover downloads.
	if entries, _ := os.ReadDir(filepath.Join(root, "var/lib/zenitdeck/k8sprov/downloads")); len(entries) != 0 {
		t.Errorf("leftover downloads: %v", entries)
	}

	// Second run: idempotent, no download, no restart.
	dl.got = nil
	before := len(r.lines())
	res, err = m.Install(ctx, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.GetChanged() || len(dl.got) != 0 {
		t.Errorf("rerun changed=%v downloads=%v", res.GetChanged(), dl.got)
	}
	for _, l := range r.lines()[before:] {
		if strings.Contains(l, "restart") {
			t.Errorf("rerun restarted: %v", l)
		}
	}

	// Changed configuration: rewritten and restarted, still no download.
	req.Params.Config.NodeLabels = map[string]string{"pool": "a"}
	res, err = m.Install(ctx, req, nil)
	if err != nil || !res.GetChanged() || len(dl.got) != 0 {
		t.Fatalf("reconfigure: %v %v %v", res, err, dl.got)
	}

	// Other version: refused (use upgrade).
	req.Version = k3sV2
	if _, err := m.Install(ctx, req, nil); err == nil || !strings.Contains(err.Error(), "use upgrade") {
		t.Errorf("other version err = %v", err)
	}
	// Other role: refused.
	if _, err := m.Install(ctx, InstallRequest{Distro: DistroK3s, Role: RoleAgent, Version: k3sV1}, nil); err == nil {
		t.Error("role change accepted")
	}
	// Other distribution: refused.
	if _, err := m.Install(ctx, InstallRequest{Distro: DistroRKE2, Role: RoleServer, Version: "v1.31.4+rke2r1"}, nil); err == nil {
		t.Error("second distribution accepted")
	}

	// Status and join token.
	mustWrite(t, filepath.Join(root, "var/lib/rancher/k3s/server/token"), token+"\n", 0o600)
	mustWrite(t, filepath.Join(root, "etc/rancher/k3s/k3s.yaml"), "kubeconfig", 0o600)
	r.stdout["get --raw /readyz"] = "ok"
	st, err := m.NodeStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !st.GetInstalled() || st.GetVersion() != k3sV1 || st.GetRole() != agentv1.KubernetesNodeRole_KUBERNETES_NODE_ROLE_SERVER ||
		st.GetNodeName() != "cp-2" || !st.GetManagedConfig() || !st.GetApiReady() || st.GetUnitState() != "active" {
		t.Errorf("status = %v", st)
	}
	tok, err := m.ReadJoinToken(ctx, &agentv1.KubernetesReadJoinToken{Distribution: k3s})
	if err != nil || tok.GetToken() != token {
		t.Errorf("token = %v %v", tok, err)
	}
	// The token field is marked debug_redact for tooling that honors it.
	fd := tok.ProtoReflect().Descriptor().Fields().ByName("token")
	if !fd.Options().(*descriptorpb.FieldOptions).GetDebugRedact() {
		t.Error("token is not marked debug_redact")
	}
	mustWrite(t, filepath.Join(root, "var/lib/rancher/k3s/server/token"), "bad token\nwith lines", 0o600)
	if _, err := m.ReadJoinToken(ctx, &agentv1.KubernetesReadJoinToken{Distribution: k3s}); err == nil || strings.Contains(err.Error(), "bad token") {
		t.Errorf("bad token err = %v", err)
	}
}

func TestInstallVerification(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		setup   func(t *testing.T, m *Manager, dl *fakeDownloader)
		wantErr string
	}{
		{"checksum mismatch", func(t *testing.T, m *Manager, dl *fakeDownloader) {
			dl.release(t, &m.Cfg, DistroK3s, k3sV1, "amd64", []byte("#fake k3s "+k3sV1), nil)
			dl.files[artifactURL(m.Cfg.K3s.ArtifactBaseURL, k3sV1, "k3s")] = []byte("tampered")
		}, "SHA-256 mismatch"},
		{"not listed", func(t *testing.T, m *Manager, dl *fakeDownloader) {
			dl.release(t, &m.Cfg, DistroK3s, k3sV1, "amd64", []byte("x"), nil)
			dl.files[artifactURL(m.Cfg.K3s.ArtifactBaseURL, k3sV1, "sha256sum-amd64.txt")] = []byte(strings.Repeat("a", 64) + "  other\n")
		}, "not listed"},
		{"pin mismatch", func(t *testing.T, m *Manager, dl *fakeDownloader) {
			dl.release(t, &m.Cfg, DistroK3s, k3sV1, "amd64", []byte("#fake k3s "+k3sV1), nil)
			m.Cfg.K3s.PinnedSHA256 = map[string]string{k3sV1 + "/k3s": strings.Repeat("0", 64)}
		}, "pinned"},
		{"pin required", func(t *testing.T, m *Manager, dl *fakeDownloader) {
			dl.release(t, &m.Cfg, DistroK3s, k3sV1, "amd64", []byte("#fake k3s "+k3sV1), nil)
			m.Cfg.K3s.RequirePins = true
		}, "require_pins"},
		{"pin match", func(t *testing.T, m *Manager, dl *fakeDownloader) {
			b := []byte("#fake k3s " + k3sV1)
			dl.release(t, &m.Cfg, DistroK3s, k3sV1, "amd64", b, nil)
			m.Cfg.K3s.PinnedSHA256 = map[string]string{k3sV1 + "/k3s": sum(b)}
			m.Cfg.K3s.RequirePins = true
		}, ""},
		{"missing release", func(*testing.T, *Manager, *fakeDownloader) {}, "404"},
		{"unsupported arch", func(t *testing.T, m *Manager, _ *fakeDownloader) { m.Arch = "s390x" }, "architecture"},
		{"start fails", func(t *testing.T, m *Manager, dl *fakeDownloader) {
			dl.release(t, &m.Cfg, DistroK3s, k3sV1, "amd64", []byte("#fake k3s "+k3sV1), nil)
			m.Sys.Runner.(*fakeRunner).fail["restart k3s.service"] = "Job for k3s.service failed"
		}, "Job for k3s.service failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, _, dl := testManager(t)
			tt.setup(t, m, dl)
			_, err := m.Install(ctx, InstallRequest{Distro: DistroK3s, Role: RoleServer, Version: k3sV1, Params: NodeParams{ClusterInit: true}}, nil)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			if tt.name != "start fails" {
				if _, err := os.Stat(filepath.Join(m.Sys.Root, "usr/local/bin/k3s")); err == nil {
					t.Error("binary installed despite failed verification")
				}
			}
		})
	}
}

func TestInstallRKE2AgentFromTarball(t *testing.T) {
	ctx := context.Background()
	m, r, dl := testManager(t)
	root := m.Sys.Root
	m.Arch = "arm64"
	const v = "v1.31.4+rke2r1"
	dl.release(t, &m.Cfg, DistroRKE2, v, "arm64", rke2Tarball(t, v), nil)
	res, err := m.Install(ctx, InstallRequest{Distro: DistroRKE2, Role: RoleAgent, Version: v,
		Params: NodeParams{ServerURL: "https://10.0.0.1:9345", Token: token}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.GetUnit() != "rke2-agent.service" || res.GetBinarySha256() != sum([]byte("#fake rke2 "+v)) {
		t.Errorf("result = %v", res)
	}
	if !strings.HasSuffix(dl.got[1], "/v1.31.4%2Brke2r1/rke2.linux-arm64.tar.gz") {
		t.Errorf("downloads = %v", dl.got)
	}
	for _, p := range []string{"usr/local/bin/rke2", "usr/local/bin/rke2-uninstall.sh", "usr/local/share/rke2/rke2-cis-sysctl.conf",
		"etc/rancher/rke2/config.yaml", "etc/systemd/system/rke2-agent.service"} {
		if _, err := os.Stat(filepath.Join(root, p)); err != nil {
			t.Errorf("missing %s", p)
		}
	}
	// Hostile and non-allowlisted entries are not extracted.
	for _, p := range []string{"etc/evil", "escape", "usr/escape", "usr/local/share/rke2/link", "usr/local/lib/systemd/system/rke2-server.service"} {
		if _, err := os.Lstat(filepath.Join(root, p)); err == nil {
			t.Errorf("extracted %s", p)
		}
	}
	if !r.has("enable rke2-agent.service") {
		t.Error("unit not enabled")
	}
	st, err := m.NodeStatus(ctx)
	if err != nil || st.GetRole() != agentv1.KubernetesNodeRole_KUBERNETES_NODE_ROLE_AGENT || st.GetVersion() != v {
		t.Errorf("status = %v %v", st, err)
	}
	if _, err := m.ReadJoinToken(ctx, &agentv1.KubernetesReadJoinToken{Distribution: rke2}); err == nil {
		t.Error("join token readable on an agent")
	}
}

func TestUpgrade(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name        string
		target      string
		wantErr     string
		wantChanged bool
	}{
		{"patch", "v1.31.5+k3s1", "", true},
		{"minor", k3sV2, "", true},
		{"same", k3sV1, "", false},
		{"downgrade", "v1.31.3+k3s1", "downgrade", false},
		{"skip minor", "v1.33.0+k3s1", "skips a minor", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, r, dl := testManager(t)
			dl.release(t, &m.Cfg, DistroK3s, k3sV1, "amd64", []byte("#fake k3s "+k3sV1), nil)
			if _, err := m.Install(ctx, InstallRequest{Distro: DistroK3s, Role: RoleAgent, Version: k3sV1,
				Params: NodeParams{ServerURL: "https://10.0.0.1:6443", Token: token}}, nil); err != nil {
				t.Fatal(err)
			}
			dl.release(t, &m.Cfg, DistroK3s, tt.target, "amd64", []byte("#fake k3s "+tt.target), nil)
			before := len(r.lines())
			res, err := m.Upgrade(ctx, &agentv1.KubernetesUpgrade{Distribution: k3s, Version: tt.target}, nil)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if res.GetChanged() != tt.wantChanged || res.GetVersion() != tt.target || res.GetUnit() != "k3s-agent.service" {
				t.Errorf("result = %v", res)
			}
			restarted := false
			for _, l := range r.lines()[before:] {
				restarted = restarted || strings.Contains(l, "restart k3s-agent.service")
			}
			if restarted != tt.wantChanged {
				t.Errorf("restarted = %v", restarted)
			}
			if tt.wantChanged {
				if got := readFile(t, filepath.Join(m.Sys.Root, "usr/local/bin/k3s")); got != "#fake k3s "+tt.target {
					t.Errorf("binary = %q", got)
				}
			}
		})
	}
}

func TestUninstall(t *testing.T) {
	ctx := context.Background()
	m, r, dl := testManager(t)
	root := m.Sys.Root
	dl.release(t, &m.Cfg, DistroK3s, k3sV1, "amd64", []byte("#fake k3s "+k3sV1), nil)
	if _, err := m.Install(ctx, InstallRequest{Distro: DistroK3s, Role: RoleServer, Version: k3sV1, Params: NodeParams{ClusterInit: true}}, nil); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "var/lib/rancher/k3s/server/db/etcd/member"), "x", 0o600)
	mustWrite(t, filepath.Join(root, "var/lib/kubelet/pods/x"), "x", 0o600)
	mustWrite(t, filepath.Join(root, "var/lib/rancher/other/keep"), "keep", 0o600)
	mustWrite(t, filepath.Join(root, "sys/class/net/flannel.1/type"), "1", 0o644)
	mustWrite(t, filepath.Join(root, "proc/self/mounts"), strings.Join([]string{
		"/dev/sda1 / ext4 rw 0 0",
		"shm /run/k3s/containerd/io.containerd.grpc.v1.cri/sandboxes/abc/shm tmpfs rw 0 0",
		"tmpfs /var/lib/kubelet/pods/uid/volumes/kubernetes.io~secret/tok\\040en tmpfs rw 0 0",
		"overlay /run/k3s/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs overlay rw 0 0",
		"nsfs /run/netns/cni-1234 nsfs rw 0 0",
		"/dev/sdb1 /var/lib/kubeletdata ext4 rw 0 0",
	}, "\n"), 0o644)

	// Wrong distribution is refused.
	if _, err := m.Uninstall(ctx, &agentv1.KubernetesUninstall{Distribution: rke2}, nil); err == nil {
		t.Fatal("wrong distribution accepted")
	}
	res, err := m.Uninstall(ctx, &agentv1.KubernetesUninstall{Distribution: k3s}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.GetChanged() || res.GetUnitState() != "removed" {
		t.Errorf("result = %v", res)
	}
	lines := strings.Join(r.lines(), "\n")
	for _, want := range []string{
		"systemctl disable --now k3s.service",
		"umount -l /var/lib/kubelet/pods/uid/volumes/kubernetes.io~secret/tok en",
		"umount -l /run/k3s/containerd/io.containerd.grpc.v1.cri/sandboxes/abc/shm",
		"umount -l /run/netns/cni-1234",
		"ip link delete flannel.1",
	} {
		if !strings.Contains(lines, want) {
			t.Errorf("missing %q in\n%s", want, lines)
		}
	}
	if strings.Contains(lines, "kubeletdata") || strings.Contains(lines, "umount -l / ") || strings.Contains(lines, "cni0") {
		t.Errorf("unexpected commands:\n%s", lines)
	}
	for _, p := range []string{"usr/local/bin/k3s", "etc/rancher/k3s", "var/lib/rancher/k3s", "var/lib/kubelet", "etc/systemd/system/k3s.service"} {
		if _, err := os.Stat(filepath.Join(root, p)); err == nil {
			t.Errorf("%s not removed", p)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "var/lib/rancher/other/keep")); err != nil {
		t.Error("unrelated data removed")
	}
	// Nothing installed any more: no-op.
	res, err = m.Uninstall(ctx, &agentv1.KubernetesUninstall{Distribution: k3s}, nil)
	if err != nil || res.GetChanged() {
		t.Errorf("second uninstall = %v %v", res, err)
	}
}

func TestUninstallStopsOnUmountFailure(t *testing.T) {
	ctx := context.Background()
	m, r, dl := testManager(t)
	root := m.Sys.Root
	dl.release(t, &m.Cfg, DistroK3s, k3sV1, "amd64", []byte("#fake k3s "+k3sV1), nil)
	if _, err := m.Install(ctx, InstallRequest{Distro: DistroK3s, Role: RoleServer, Version: k3sV1, Params: NodeParams{ClusterInit: true}}, nil); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "proc/self/mounts"), "nfs /var/lib/kubelet/pods/u/volumes/nfs nfs rw 0 0\n", 0o644)
	r.fail["umount"] = "target is busy"
	if _, err := m.Uninstall(ctx, &agentv1.KubernetesUninstall{Distribution: k3s}, nil); err == nil || !strings.Contains(err.Error(), "nothing was deleted") {
		t.Fatalf("err = %v", err)
	}
	for _, p := range []string{"usr/local/bin/k3s", "etc/rancher/k3s/config.yaml"} {
		if _, err := os.Stat(filepath.Join(root, p)); err != nil {
			t.Errorf("%s deleted although unmount failed", p)
		}
	}
}

func TestUninstallFailsClosedWithoutMountsFile(t *testing.T) {
	ctx := context.Background()
	m, _, dl := testManager(t)
	root := m.Sys.Root
	dl.release(t, &m.Cfg, DistroK3s, k3sV1, "amd64", []byte("#fake k3s "+k3sV1), nil)
	if _, err := m.Install(ctx, InstallRequest{Distro: DistroK3s, Role: RoleServer, Version: k3sV1, Params: NodeParams{ClusterInit: true}}, nil); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "var/lib/kubelet/pods/active/vol/data"), "precious", 0o600)
	if _, err := m.Uninstall(ctx, &agentv1.KubernetesUninstall{Distribution: k3s}, nil); err == nil || !strings.Contains(err.Error(), "/proc/self/mounts") {
		t.Fatalf("err = %v, want /proc/self/mounts failure", err)
	}
	for _, p := range []string{"usr/local/bin/k3s", "etc/rancher/k3s/config.yaml", "var/lib/kubelet/pods/active/vol/data"} {
		if _, err := os.Stat(filepath.Join(root, p)); err != nil {
			t.Errorf("%s deleted although /proc/self/mounts could not be read", p)
		}
	}
}

func TestUninstallPartialUmountFailureDeletesNothing(t *testing.T) {
	ctx := context.Background()
	m, r, dl := testManager(t)
	root := m.Sys.Root
	dl.release(t, &m.Cfg, DistroK3s, k3sV1, "amd64", []byte("#fake k3s "+k3sV1), nil)
	if _, err := m.Install(ctx, InstallRequest{Distro: DistroK3s, Role: RoleServer, Version: k3sV1, Params: NodeParams{ClusterInit: true}}, nil); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(root, "var/lib/kubelet/custom/data"), "keep", 0o600)
	mustWrite(t, filepath.Join(root, "proc/self/mounts"), strings.Join([]string{
		"tmpfs /var/lib/kubelet/pods/u/volumes/a/sub tmpfs rw 0 0",
		"nfs /var/lib/kubelet/custom nfs rw 0 0",
	}, "\n"), 0o644)
	r.fail["umount -l /var/lib/kubelet/custom"] = "device is busy"
	if _, err := m.Uninstall(ctx, &agentv1.KubernetesUninstall{Distribution: k3s}, nil); err == nil || !strings.Contains(err.Error(), "nothing was deleted") {
		t.Fatalf("err = %v, want partial unmount failure", err)
	}
	if !r.has("umount -l /var/lib/kubelet/pods/u/volumes/a/sub") {
		t.Error("expected deeper mount to be attempted first")
	}
	for _, p := range []string{"usr/local/bin/k3s", "etc/rancher/k3s/config.yaml", "var/lib/kubelet/custom/data"} {
		if _, err := os.Stat(filepath.Join(root, p)); err != nil {
			t.Errorf("%s deleted although a mount failed to unmount", p)
		}
	}
}

func TestExtractRKE2SizeOverflow(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	first := []byte("#fake rke2")
	if err := tw.WriteHeader(&tar.Header{Name: "./bin/rke2", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(first))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(first); err != nil {
		t.Fatal(err)
	}
	// Claim MaxInt64-5 so total + h.Size would overflow signed int64 without the safe subtraction check.
	if err := tw.WriteHeader(&tar.Header{Name: "./share/rke2/bomb", Typeflag: tar.TypeReg, Mode: 0o644, Size: math.MaxInt64 - 5}); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	tarball := filepath.Join(t.TempDir(), "rke2.tar.gz")
	if err := os.WriteFile(tarball, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := extractRKE2(tarball, t.TempDir(), math.MaxInt64); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("err = %v, want content too large", err)
	}
}

func installedServer(t *testing.T) (*Manager, *fakeRunner) {
	t.Helper()
	m, r, dl := testManager(t)
	dl.release(t, &m.Cfg, DistroK3s, k3sV1, "amd64", []byte("#fake k3s "+k3sV1), nil)
	if _, err := m.Install(context.Background(), InstallRequest{Distro: DistroK3s, Role: RoleServer, Version: k3sV1,
		Params: NodeParams{ClusterInit: true}}, nil); err != nil {
		t.Fatal(err)
	}
	return m, r
}

func TestEtcdSnapshots(t *testing.T) {
	ctx := context.Background()
	m, r := installedServer(t)
	r.stdout["etcd-snapshot ls"] = `Name                              Location                                                                       Size    Created
etcd-snapshot-cp-1-1733400000     file:///var/lib/rancher/k3s/server/db/snapshots/etcd-snapshot-cp-1-1733400000 2654240 2024-12-05T12:00:00Z
manual-cp-1-1733500000            s3://etcd-backups/prod/manual-cp-1-1733500000                                  2654999 2024-12-06T15:46:40Z
manual-cp-1-1733400100            s3://etcd-backups/prod/manual-cp-1-1733400100                                  2654000 2024-12-05T12:01:40Z
garbage line
`
	s3 := &agentv1.KubernetesS3Config{Endpoint: "s3.example.org", Bucket: "etcd-backups", Folder: "prod", AccessKey: "AKID", SecretKey: "S3SECRETKEY"}
	res, err := m.EtcdSnapshot(ctx, &agentv1.KubernetesEtcdSnapshot{Distribution: k3s, Name: "manual", S3: s3}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.GetSnapshots()) != 3 || res.GetCreatedName() != "manual-cp-1-1733500000" || res.GetSnapshots()[0].GetSizeBytes() != 2654240 {
		t.Errorf("result = %v", res)
	}
	var save string
	for _, c := range r.calls {
		if len(c.Args) > 1 && c.Args[1] == "save" {
			save = strings.Join(c.Args, " ")
			if !contains(c.Env, "AWS_SECRET_ACCESS_KEY=S3SECRETKEY") || !contains(c.Env, "AWS_ACCESS_KEY_ID=AKID") {
				t.Errorf("credentials not in env: %v", c.Env)
			}
		}
	}
	if save != "etcd-snapshot save --name manual --etcd-s3 --etcd-s3-endpoint=s3.example.org --etcd-s3-bucket=etcd-backups --etcd-s3-folder=prod" {
		t.Errorf("save = %q", save)
	}
	for _, l := range r.lines() {
		if strings.Contains(l, "S3SECRETKEY") || strings.Contains(l, "AKID") {
			t.Errorf("credential on command line: %s", l)
		}
	}
	list, err := m.EtcdSnapshotList(ctx, &agentv1.KubernetesEtcdSnapshotList{Distribution: k3s})
	if err != nil || len(list.GetSnapshots()) != 3 {
		t.Errorf("list = %v %v", list, err)
	}
}

func TestEtcdRestore(t *testing.T) {
	ctx := context.Background()
	restore := agentv1.KubernetesRestoreMode_KUBERNETES_RESTORE_MODE_RESTORE
	rejoin := agentv1.KubernetesRestoreMode_KUBERNETES_RESTORE_MODE_REJOIN

	t.Run("refused while running", func(t *testing.T) {
		m, _ := installedServer(t)
		_, err := m.EtcdRestore(ctx, &agentv1.KubernetesEtcdRestore{Distribution: k3s, Mode: restore, Snapshot: "snap-1"}, nil)
		if err == nil || !strings.Contains(err.Error(), "stop it") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("local snapshot", func(t *testing.T) {
		m, r := installedServer(t)
		if _, err := m.ServiceControl(ctx, &agentv1.KubernetesServiceControl{Distribution: k3s,
			Operation: agentv1.KubernetesServiceOperation_KUBERNETES_SERVICE_OPERATION_STOP}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.EtcdRestore(ctx, &agentv1.KubernetesEtcdRestore{Distribution: k3s, Mode: restore, Snapshot: "snap-1"}, nil); err == nil {
			t.Fatal("missing snapshot accepted")
		}
		snap := filepath.Join(m.Sys.Root, "var/lib/rancher/k3s/server/db/snapshots/snap-1")
		mustWrite(t, snap, "etcd", 0o600)
		res, err := m.EtcdRestore(ctx, &agentv1.KubernetesEtcdRestore{Distribution: k3s, Mode: restore, Snapshot: "snap-1"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.GetUnitState() != "active" {
			t.Errorf("result = %v", res)
		}
		if !r.has("/usr/local/bin/k3s server --cluster-reset --cluster-reset-restore-path="+snap) || !r.has("systemctl start k3s.service") {
			t.Errorf("commands = %v", r.lines())
		}
	})
	t.Run("rejoin", func(t *testing.T) {
		m, r := installedServer(t)
		m.Now = func() time.Time { return time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC) }
		mustWrite(t, filepath.Join(m.Sys.Root, "var/lib/rancher/k3s/server/db/etcd/member"), "x", 0o600)
		res, err := m.EtcdRestore(ctx, &agentv1.KubernetesEtcdRestore{Distribution: k3s, Mode: rejoin}, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := "/var/lib/rancher/k3s/server/db.zenitdeck-20261207T100000Z"
		if res.GetMovedDataDir() != want {
			t.Errorf("moved = %q", res.GetMovedDataDir())
		}
		if _, err := os.Stat(filepath.Join(m.Sys.Root, want, "etcd/member")); err != nil {
			t.Error("data not moved")
		}
		if !r.has("systemctl stop k3s.service") || !r.has("systemctl start k3s.service") {
			t.Errorf("commands = %v", r.lines())
		}
	})
}

func TestApplyBootstrapManifest(t *testing.T) {
	ctx := context.Background()
	m, r := installedServer(t)
	manifest := []byte("apiVersion: v1\nkind: Secret\nmetadata:\n  name: enroll\nstringData:\n  token: ENROLLSECRET\n")
	op := &agentv1.KubernetesApplyBootstrapManifest{Distribution: k3s, Yaml: manifest}
	if _, err := m.ApplyBootstrapManifest(ctx, op); err == nil || !strings.Contains(err.Error(), "kubeconfig") {
		t.Fatalf("without kubeconfig err = %v", err)
	}
	mustWrite(t, filepath.Join(m.Sys.Root, "etc/rancher/k3s/k3s.yaml"), "kubeconfig", 0o600)
	r.stdout["apply --server-side"] = "namespace/zenitdeck serverside-applied\nsecret/enroll serverside-applied\n"
	res, err := m.ApplyBootstrapManifest(ctx, op)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.GetObjects()) != 2 {
		t.Errorf("objects = %v", res.GetObjects())
	}
	var apply []string
	for _, c := range r.calls {
		if len(c.Args) > 3 && c.Args[3] == "apply" {
			apply = c.Args
		}
	}
	if len(apply) == 0 || apply[0] != "kubectl" || apply[1] != "--kubeconfig" || !strings.HasSuffix(apply[2], "/etc/rancher/k3s/k3s.yaml") {
		t.Fatalf("apply = %v", apply)
	}
	// The temporary manifest is removed.
	if _, err := os.Stat(apply[len(apply)-1]); !os.IsNotExist(err) {
		t.Errorf("manifest left behind: %v", err)
	}
	delete(r.stdout, "apply --server-side")
	r.fail["apply --server-side"] = "some noise with ENROLLSECRET\nerror: unable to recognize \"x\": no matches"
	_, err = m.ApplyBootstrapManifest(ctx, op)
	if err == nil || strings.Contains(err.Error(), "ENROLLSECRET") || !strings.Contains(err.Error(), "unable to recognize") {
		t.Errorf("err = %v", err)
	}
}

func TestBusy(t *testing.T) {
	m, _, _ := testManager(t)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.NodeStatus(context.Background()); !errors.Is(err, ErrBusy) {
		t.Errorf("err = %v", err)
	}
}

func TestParseChecksums(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	tests := []struct {
		in      string
		want    map[string]string
		wantErr bool
	}{
		{a + "  k3s\n" + b + " *k3s-arm64\n", map[string]string{"k3s": a, "k3s-arm64": b}, false},
		{strings.ToUpper(a) + "  k3s\n# comment\n\nbad line here\n", map[string]string{"k3s": a}, false},
		{a + "  ../etc/passwd\n", nil, true},
		{a + "  k3s\n" + b + "  k3s\n", nil, true},
		{"", nil, true},
	}
	for _, tt := range tests {
		got, err := ParseChecksums([]byte(tt.in))
		if (err != nil) != tt.wantErr {
			t.Errorf("ParseChecksums(%q) err = %v", tt.in, err)
			continue
		}
		for k, v := range tt.want {
			if got[k] != v {
				t.Errorf("ParseChecksums(%q)[%s] = %q", tt.in, k, got[k])
			}
		}
	}
}
