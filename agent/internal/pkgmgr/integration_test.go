package pkgmgr

// Integration tests against real package managers in containers.
//
// They run only with ZENITDECK_PKG_INTEGRATION=1 and a working docker CLI:
//
//	ZENITDECK_PKG_INTEGRATION=1 go test -run TestIntegrationContainers -v ./internal/pkgmgr/
//
// The test binary is built statically, mounted into each container and runs
// TestInContainer there (as root, with the real ExecRunner and file system).
// Images that cannot be pulled (e.g. Docker Hub rate limits) are skipped.
//
// Environment:
//
//	ZENITDECK_PKG_IMAGES     comma separated image list (default: see defaultImages),
//	                         e.g. mirror.gcr.io/library/debian:12 to avoid Docker Hub
//	ZENITDECK_PKG_CA_BUNDLE  PEM file added to the trust store in the container
//	                         (for TLS intercepting proxies)
//	ZENITDECK_PKG_UPGRADE=0  skip the upgrade step (faster)
//
// testcontainers-go is not used to keep the agent module free of test-only
// dependencies; the docker CLI is started with argument arrays.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var defaultImages = []string{"debian:12", "ubuntu:24.04", "rockylinux:9", "fedora:43", "archlinux:latest"}

const inContainerEnv = "ZENITDECK_PKG_INCONTAINER"

func TestIntegrationContainers(t *testing.T) {
	if os.Getenv("ZENITDECK_PKG_INTEGRATION") != "1" {
		t.Skip("set ZENITDECK_PKG_INTEGRATION=1 to run container integration tests")
	}
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("docker not found")
	}
	if out, err := exec.Command(docker, "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
		t.Skipf("docker not usable: %v %s", err, out)
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not found")
	}
	bin := filepath.Join(t.TempDir(), "pkgmgr.test")
	build := exec.Command(goBin, "test", "-c", "-o", bin, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build test binary: %v\n%s", err, out)
	}
	images := defaultImages
	if s := os.Getenv("ZENITDECK_PKG_IMAGES"); s != "" {
		images = strings.Split(s, ",")
	}
	ca := os.Getenv("ZENITDECK_PKG_CA_BUNDLE")
	for _, img := range images {
		img := strings.TrimSpace(img)
		t.Run(strings.NewReplacer("/", "_", ":", "_").Replace(img), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
			defer cancel()
			if out, err := exec.CommandContext(ctx, docker, "image", "inspect", img).CombinedOutput(); err != nil {
				if out, err := exec.CommandContext(ctx, docker, "pull", "-q", img).CombinedOutput(); err != nil {
					t.Skipf("cannot pull %s (rate limit?): %v %s", img, err, strings.TrimSpace(string(out)))
				}
			} else {
				_ = out
			}
			args := []string{"run", "--rm", "-v", bin + ":/zenitdeck-pkgmgr.test:ro", "-e", inContainerEnv + "=1",
				"-e", "ZENITDECK_PKG_UPGRADE=" + os.Getenv("ZENITDECK_PKG_UPGRADE")}
			for _, k := range passEnv {
				if v := os.Getenv(k); v != "" && !strings.Contains(v, "127.0.0.1") && !strings.Contains(v, "localhost") {
					args = append(args, "-e", k+"="+v)
				}
			}
			if ca != "" {
				for _, dst := range []string{
					"/usr/local/share/ca-certificates/zenitdeck-test.crt",
					"/etc/pki/ca-trust/source/anchors/zenitdeck-test.crt",
					"/etc/ca-certificates/trust-source/anchors/zenitdeck-test.crt",
				} {
					args = append(args, "-v", ca+":"+dst+":ro")
				}
			}
			args = append(args, img, "/zenitdeck-pkgmgr.test", "-test.run", "^TestInContainer$", "-test.v", "-test.timeout", "18m")
			out, err := exec.CommandContext(ctx, docker, args...).CombinedOutput()
			t.Logf("%s", out)
			if err != nil {
				t.Fatalf("in-container test failed: %v", err)
			}
		})
	}
}

// TestInContainer runs inside a disposable container (see above).
func TestInContainer(t *testing.T) {
	if os.Getenv(inContainerEnv) != "1" {
		t.Skip("only runs inside the integration test container")
	}
	ctx := context.Background()
	sys := HostSystem()
	// Trust an injected CA bundle (proxy environments).
	for _, c := range [][]string{{"update-ca-trust"}, {"trust", "extract-compat"}, {"update-ca-certificates"}} {
		if sys.Has(c[0]) {
			_, _ = sys.run(ctx, c[0], c[1:], nil, nil)
		}
	}
	cfg := DefaultConfig()
	cfg.Pacman.DBPath = "/var/tmp/zenitdeck-pacman-db"
	m, err := Detect(sys, cfg)
	if err != nil || m == nil {
		t.Fatalf("detect: %v %v", m, err)
	}
	m = Exclusive(m, &Guard{})
	t.Logf("manager %s", m.Name())

	if err := m.Refresh(ctx); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	all, err := m.ListUpgrades(ctx, false)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	sec, err := m.ListUpgrades(ctx, true)
	if err != nil {
		t.Fatalf("list security: %v", err)
	}
	t.Logf("%d upgrades, %d security (security info: %v, refreshed %v)", len(all.Upgrades), len(sec.Upgrades), all.SecurityInfoAvailable, all.RefreshedAt)
	for _, u := range all.Upgrades {
		t.Logf("  %+v", u)
		if u.Name == "" || u.CandidateVersion == "" {
			t.Errorf("incomplete entry %+v", u)
		}
	}
	ri, err := m.RebootStatus(ctx)
	if err != nil {
		t.Fatalf("reboot status: %v", err)
	}
	t.Logf("reboot: %+v", ri)

	if os.Getenv("ZENITDECK_PKG_UPGRADE") == "0" || len(all.Upgrades) == 0 {
		return
	}
	mode, names := ModeSecurity, []string(nil)
	switch {
	case m.Name() == NamePacman:
		mode = ModeAll
		if _, err := m.Upgrade(ctx, ModeNames, []string{"openssl"}, false, nil); !errors.Is(err, ErrUnsupported) {
			t.Errorf("pacman names upgrade: %v", err)
		}
	case len(sec.Upgrades) == 0:
		mode, names = ModeNames, []string{all.Upgrades[0].Name}
	}
	lines := 0
	rep, err := m.Upgrade(ctx, mode, names, true, func(string) { lines++ })
	if err != nil {
		t.Fatalf("upgrade %v: %v\n%s", mode, err, tailOf(rep))
	}
	t.Logf("upgrade %v: upgraded %v failed %v exit %d reboot %v (%d output lines)", mode, rep.Upgraded, rep.Failed, rep.ExitCode, rep.RebootRequired, lines)
	if len(rep.Failed) != 0 || len(rep.Upgraded) == 0 || lines == 0 {
		t.Errorf("unexpected report, tail:\n%s", rep.LogTail)
	}
}

func tailOf(r *Report) string {
	if r == nil {
		return ""
	}
	return r.LogTail
}
