package k8sprov

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"
)

// fakeDownloader serves artifacts from a map URL -> content.
type fakeDownloader struct {
	files map[string][]byte
	got   []string
}

func (f *fakeDownloader) Fetch(_ context.Context, u string, w io.Writer, limit int64) (int64, error) {
	f.got = append(f.got, u)
	b, ok := f.files[u]
	if !ok {
		return 0, fmt.Errorf("GET %s: HTTP 404", u)
	}
	if int64(len(b)) > limit {
		return 0, fmt.Errorf("too large")
	}
	n, err := w.Write(b)
	return int64(n), err
}

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// release adds a release (binary + checksum file) to the downloader.
func (f *fakeDownloader) release(t *testing.T, cfg *Config, distro, version, arch string, artifact []byte, airgap []byte) {
	t.Helper()
	dc, _ := cfg.Distro(distro)
	l := layout{name: distro, cfg: dc}
	var sums strings.Builder
	f.files[artifactURL(dc.ArtifactBaseURL, version, l.artifact(arch))] = artifact
	fmt.Fprintf(&sums, "%s  %s\n", sum(artifact), l.artifact(arch))
	if airgap != nil {
		f.files[artifactURL(dc.ArtifactBaseURL, version, l.airgapArtifact(arch))] = airgap
		fmt.Fprintf(&sums, "%s  %s\n", sum(airgap), l.airgapArtifact(arch))
	}
	fmt.Fprintf(&sums, "%s  other-file.txt\n", strings.Repeat("a", 64))
	f.files[artifactURL(dc.ArtifactBaseURL, version, l.checksumFile(arch))] = []byte(sums.String())
}

// rke2Tarball builds a tarball like the RKE2 release (plus hostile entries).
func rke2Tarball(t *testing.T, version string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(name string, typ byte, content string) {
		h := &tar.Header{Name: name, Typeflag: typ, Mode: 0o755, Size: int64(len(content))}
		if typ == tar.TypeSymlink {
			h.Linkname = "/etc/passwd"
			h.Size = 0
			content = ""
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	add("./bin/rke2", tar.TypeReg, "#fake rke2 "+version)
	add("./bin/rke2-killall.sh", tar.TypeReg, "#!/bin/sh\n")
	add("./bin/rke2-uninstall.sh", tar.TypeReg, "#!/bin/sh\n")
	add("./lib/systemd/system/rke2-server.service", tar.TypeReg, "[Unit]\n")
	add("./share/rke2/rke2-cis-sysctl.conf", tar.TypeReg, "x=1\n")
	add("../../etc/evil", tar.TypeReg, "evil")
	add("bin/../../escape", tar.TypeReg, "evil")
	add("./share/rke2/link", tar.TypeSymlink, "")
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// fakeRunner simulates systemctl, the distribution binaries, kubectl,
// umount and ip.
type fakeRunner struct {
	mu     sync.Mutex
	root   string
	calls  []pkgmgr.Command
	states map[string]string
	// fail makes commands whose joined argv contains the key fail with the value as stderr.
	fail map[string]string
	// stdout overrides the output of commands whose joined argv contains the key.
	stdout map[string]string
}

func newFakeRunner(root string) *fakeRunner {
	return &fakeRunner{root: root, states: map[string]string{}, fail: map[string]string{}, stdout: map[string]string{}}
}

func (r *fakeRunner) argv(c pkgmgr.Command) string {
	return strings.TrimPrefix(c.Path, r.root) + " " + strings.Join(c.Args, " ")
}

func (r *fakeRunner) Run(_ context.Context, c pkgmgr.Command) (pkgmgr.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, c)
	line := r.argv(c)
	for k, v := range r.fail {
		if strings.Contains(line, k) {
			return pkgmgr.Result{ExitCode: 1, Stderr: v}, nil
		}
	}
	for k, v := range r.stdout {
		if strings.Contains(line, k) {
			return pkgmgr.Result{Stdout: v}, nil
		}
	}
	base := filepath.Base(c.Path)
	switch {
	case base == "systemctl" && len(c.Args) >= 1:
		unit := c.Args[len(c.Args)-1]
		switch c.Args[0] {
		case "show":
			st := r.states[unit]
			if st == "" {
				st = "inactive"
			}
			return pkgmgr.Result{Stdout: st + "\n"}, nil
		case "restart", "start":
			r.states[unit] = "active"
		case "stop":
			r.states[unit] = "inactive"
		case "disable":
			r.states[unit] = "inactive"
		}
		return pkgmgr.Result{}, nil
	case len(c.Args) == 1 && c.Args[0] == "--version":
		data, err := os.ReadFile(c.Path)
		if err != nil {
			return pkgmgr.Result{ExitCode: 127}, nil
		}
		f := strings.Fields(string(data))
		return pkgmgr.Result{Stdout: fmt.Sprintf("%s version %s (abcdef)\ngo version go1.23\n", f[1], f[2])}, nil
	}
	return pkgmgr.Result{}, nil
}

func (r *fakeRunner) lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.calls))
	for i, c := range r.calls {
		out[i] = r.argv(c)
	}
	return out
}

func (r *fakeRunner) has(sub string) bool {
	for _, l := range r.lines() {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

// testManager returns a manager on a temporary root with fake programs.
func testManager(t *testing.T) (*Manager, *fakeRunner, *fakeDownloader) {
	t.Helper()
	root := t.TempDir()
	for _, p := range []string{"systemctl", "umount", "ip"} {
		mustWrite(t, filepath.Join(root, "usr/bin", p), "#!fake", 0o755)
	}
	r := newFakeRunner(root)
	dl := &fakeDownloader{files: map[string][]byte{}}
	cfg := DefaultConfig()
	m := &Manager{Cfg: cfg, Sys: &pkgmgr.System{Root: root, Runner: r}, Download: dl, Arch: "amd64"}
	return m, r, dl
}

func mustWrite(t *testing.T, p, content string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
}
