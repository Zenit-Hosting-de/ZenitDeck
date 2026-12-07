package web

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"text/template"
)

func renderInstallScript(t *testing.T, d InstallScriptData) string {
	t.Helper()
	tmpl, err := template.New("install.sh").Funcs(template.FuncMap{"sq": shellQuote}).Parse(installScriptTemplate)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, d); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

// installEnv is a sandbox for running install.sh with stubbed system
// commands but real openssl/sha256sum signature and checksum verification.
type installEnv struct {
	root, state, serve, stubs string
	agent, unit, identity     string
	osRelease, config, sdir   string
	script                    string
}

const (
	oldAgentScript = "#!/bin/sh\necho old\n"
	newAgentScript = "#!/bin/sh\nif [ \"$1\" = enroll ]; then echo \"enroll $* token=$ZENITDECK_ENROLL_TOKEN\" >>\"$STATE/agent.log\"; exit \"${ENROLL_EXIT:-0}\"; fi\necho new\n"
)

var nextStubs = map[string]string{
	"id":    "echo 0",
	"uname": `echo "${FAKE_UNAME:-x86_64}"`,
	"openssl": `if [ "$1" = version ] && [ -n "${FAKE_OPENSSL_VERSION:-}" ]; then echo "$FAKE_OPENSSL_VERSION"; exit 0; fi
exec "$REAL_OPENSSL" "$@"`,
	"systemctl": `echo "$*" >>"$STATE/systemctl.log"
case "$1" in
show-environment) [ -z "${NO_SYSTEMD:-}" ]; exit ;;
is-active) [ -e "$STATE/active" ]; exit ;;
is-enabled) [ -e "$STATE/enabled" ]; exit ;;
list-units) cat "$STATE/units" 2>/dev/null; exit 0 ;;
stop) rm -f "$STATE/active" ;;
start) touch "$STATE/active" ;;
disable) rm -f "$STATE/enabled" "$STATE/active" ;;
enable) touch "$STATE/enabled"; if [ "$2" = --now ] && [ -z "${AGENT_DIES:-}" ]; then touch "$STATE/active"; fi ;;
esac
exit 0`,
	"install": `src="" dst=""
while [ $# -gt 0 ]; do case "$1" in -m|-o|-g) shift 2 ;; *) if [ -z "$src" ]; then src="$1"; else dst="$1"; fi; shift ;; esac; done
cp "$src" "$dst" && chmod 0755 "$dst"`,
	"curl": `out="" url=""
while [ $# -gt 0 ]; do case "$1" in -o) out="$2"; shift 2 ;; --proto|--retry) shift 2 ;; -*) shift ;; *) url="$1"; shift ;; esac; done
echo "$url" >>"$STATE/curl.log"
cp "$SERVE/${url##*/}" "$out"`,
}

func newInstallEnv(t *testing.T, panelURL string) *installEnv {
	t.Helper()
	for _, c := range []string{"bash", "openssl", "sha256sum"} {
		if _, err := exec.LookPath(c); err != nil {
			t.Skipf("%s not available", c)
		}
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := strings.TrimRight(string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), "\n")

	root := t.TempDir()
	e := &installEnv{
		root: root, state: filepath.Join(root, "state"), serve: filepath.Join(root, "serve"), stubs: filepath.Join(root, "stubs"),
		agent: filepath.Join(root, "bin", "zenitdeck-agent"), unit: filepath.Join(root, "unit", "zenitdeck-agent.service"),
		identity: filepath.Join(root, "lib", "zenitdeck", "identity.json"), osRelease: filepath.Join(root, "os-release"),
		config: filepath.Join(root, "etc", "zenitdeck"), sdir: filepath.Join(root, "lib", "zenitdeck"),
	}
	for _, d := range []string{e.state, e.serve, e.stubs, filepath.Dir(e.agent), filepath.Dir(e.unit), e.sdir, e.config} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range nextStubs {
		mustWrite(t, filepath.Join(e.stubs, name), "#!/bin/sh\n"+body+"\n", 0o755)
	}
	// Signed release as served by the panel.
	sum := sha256.Sum256([]byte(newAgentScript))
	sums := fmt.Sprintf("%s  zenitdeck-agent-linux-amd64\n", hex.EncodeToString(sum[:]))
	mustWrite(t, filepath.Join(e.serve, "zenitdeck-agent-linux-amd64"), newAgentScript, 0o644)
	mustWrite(t, filepath.Join(e.serve, "SHA256SUMS"), sums, 0o644)
	mustWrite(t, filepath.Join(e.serve, "SHA256SUMS.sig"), string(ed25519.Sign(priv, []byte(sums))), 0o644)
	mustWrite(t, e.osRelease, "NAME=\"Ubuntu\"\nID=ubuntu\nID_LIKE=debian\nVERSION_ID=\"24.04\"\nPRETTY_NAME=\"Ubuntu 24.04 LTS\"\n", 0o644)

	s := renderInstallScript(t, InstallScriptData{PanelURL: panelURL, Version: "v1.0.0", PublicKeyPEM: pubPEM})
	for old, repl := range map[string]string{
		"INSTALL_PATH=/usr/local/bin/zenitdeck-agent\n":           "INSTALL_PATH=" + e.agent + "\n",
		"UNIT_PATH=/etc/systemd/system/zenitdeck-agent.service\n": "UNIT_PATH=" + e.unit + "\n",
		"IDENTITY_PATH=/var/lib/zenitdeck/identity.json\n":        "IDENTITY_PATH=" + e.identity + "\n",
		"OS_RELEASE=/etc/os-release\n":                            "OS_RELEASE=" + e.osRelease + "\n",
		"CONFIG_DIR=/etc/zenitdeck\n":                             "CONFIG_DIR=" + e.config + "\n",
		"STATE_DIR=/var/lib/zenitdeck\n":                          "STATE_DIR=" + e.sdir + "\n",
		"RUN_DIR=/run/zenitdeck\n":                                "RUN_DIR=" + filepath.Join(root, "run") + "\n",
		"HEALTH_SECONDS=15\n":                                     "HEALTH_SECONDS=1\n",
	} {
		if !strings.Contains(s, old) {
			t.Fatalf("script lacks %q", old)
		}
		s = strings.Replace(s, old, repl, 1)
	}
	for _, prefix := range []string{"AGENT_DROPINS=", "AGENT_CACHES="} {
		i := strings.Index(s, "\n"+prefix)
		if i < 0 {
			t.Fatalf("script lacks %s", prefix)
		}
		end := strings.Index(s[i+1:], "\n")
		s = s[:i+1] + prefix + `"` + filepath.Join(root, "dropin-"+prefix[:len(prefix)-1]) + `"` + s[i+1+end:]
	}
	e.script = s
	return e
}

func mustWrite(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func (e *installEnv) run(t *testing.T, env map[string]string, args ...string) (string, error) {
	t.Helper()
	realOpenssl, _ := exec.LookPath("openssl")
	cmd := exec.Command("bash", append([]string{"-s", "--"}, args...)...)
	cmd.Stdin = strings.NewReader(e.script)
	cmd.Env = []string{"PATH=" + e.stubs + ":" + os.Getenv("PATH"), "STATE=" + e.state, "SERVE=" + e.serve,
		"REAL_OPENSSL=" + realOpenssl, "TMPDIR=" + e.root}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func TestInstallScriptScenarios(t *testing.T) {
	const token = "zdt_abcdefghijklmnopqrstuvwxyz"
	ca := "sha256:" + strings.Repeat("a", 64)
	installArgs := []string{"--token", token, "--ca", ca}

	type setup struct {
		enrolled, active bool
		osRelease        string // replaces the os-release content
		tamper           string // "binary" or "signature"
		units            string // systemctl list-units output
		workload         bool   // compose project and panel releases in STATE_DIR
	}
	tests := []struct {
		name     string
		panelURL string
		setup    setup
		env      map[string]string
		args     []string
		wantOK   bool
		wantOut  string // substring of the output
		check    func(t *testing.T, e *installEnv)
	}{
		{name: "preflight on Ubuntu 24.04", args: []string{"--preflight"}, wantOK: true, wantOut: "preflight ok: amd64"},
		{name: "preflight on Debian 11 fails", setup: setup{osRelease: "ID=debian\nVERSION_ID=\"11\"\n"},
			args: []string{"--preflight"}, wantOut: "minimum debian 12"},
		{name: "preflight on Debian 11 with --skip-distro-check", setup: setup{osRelease: "ID=debian\nVERSION_ID=\"11\"\n"},
			args: []string{"--preflight", "--skip-distro-check"}, wantOK: true, wantOut: "older than the supported minimum"},
		{name: "preflight on Ubuntu 20.04 fails", setup: setup{osRelease: "ID=ubuntu\nVERSION_ID=\"20.04\"\n"},
			args: []string{"--preflight"}, wantOut: "minimum ubuntu 22.04"},
		{name: "preflight on Rocky 8 fails", setup: setup{osRelease: "ID=\"rocky\"\nID_LIKE=\"rhel centos fedora\"\nVERSION_ID=\"8.10\"\n"},
			args: []string{"--preflight"}, wantOut: "minimum rocky 9"},
		{name: "preflight on AlmaLinux 9.4", setup: setup{osRelease: "ID=\"almalinux\"\nVERSION_ID=\"9.4\"\n"},
			args: []string{"--preflight"}, wantOK: true},
		{name: "preflight on Fedora 41", setup: setup{osRelease: "ID=fedora\nVERSION_ID=41\n"},
			args: []string{"--preflight"}, wantOK: true},
		{name: "preflight on Arch Linux", setup: setup{osRelease: "ID=arch\nBUILD_ID=rolling\n"},
			args: []string{"--preflight"}, wantOK: true},
		{name: "preflight on a Debian derivative warns", setup: setup{osRelease: "ID=linuxmint\nID_LIKE=\"ubuntu debian\"\nVERSION_ID=22\n"},
			args: []string{"--preflight"}, wantOK: true, wantOut: "continuing as a debian derivative"},
		{name: "preflight without os-release warns", setup: setup{osRelease: "-"},
			args: []string{"--preflight"}, wantOK: true, wantOut: "distribution not checked"},
		{name: "preflight on arm64", env: map[string]string{"FAKE_UNAME": "aarch64"}, args: []string{"--preflight"}, wantOK: true, wantOut: "preflight ok: arm64"},
		{name: "unsupported architecture", env: map[string]string{"FAKE_UNAME": "armv7l"}, args: []string{"--preflight"}, wantOut: "unsupported architecture armv7l"},
		{name: "without systemd", env: map[string]string{"NO_SYSTEMD": "1"}, args: []string{"--preflight"}, wantOut: "systemd is not running"},
		{name: "OpenSSL 1.1 is rejected with a hint", env: map[string]string{"FAKE_OPENSSL_VERSION": "OpenSSL 1.1.1k  FIPS 25 Mar 2021"},
			args: []string{"--preflight"}, wantOut: "apt-get install -y curl openssl"},
		{name: "plain http panel is refused", panelURL: "http://deck.example.org", args: installArgs, wantOut: "plain http"},
		{name: "plain http panel with --allow-http", panelURL: "http://deck.example.org", args: []string{"--preflight", "--allow-http"}, wantOK: true},
		{name: "--purge without --uninstall", args: append([]string{"--purge"}, installArgs...), wantOut: "only valid with --uninstall"},
		{name: "--ca with --upgrade", args: []string{"--upgrade", "--ca", ca}, wantOut: "only valid for an installation"},

		{name: "fresh install", args: installArgs, wantOK: true, wantOut: "installed and running",
			check: func(t *testing.T, e *installEnv) {
				assertAgent(t, e, "new")
				assertFile(t, e.state, "active", true)
				log, _ := os.ReadFile(filepath.Join(e.state, "agent.log"))
				if want := "enroll enroll --panel https://deck.example.org --ca " + ca + " token=" + token; strings.TrimSpace(string(log)) != want {
					t.Fatalf("enroll call %q, want %q", log, want)
				}
				if !exists(e.unit) {
					t.Fatal("unit not written")
				}
			}},
		{name: "failed first install removes binary and unit", env: map[string]string{"ENROLL_EXIT": "1"}, args: installArgs, wantOut: "enrollment failed",
			check: func(t *testing.T, e *installEnv) {
				if exists(e.agent) || exists(e.unit) {
					t.Fatal("binary or unit left behind")
				}
				assertFile(t, e.state, "active", false)
			}},
		{name: "enrolled host is left alone", setup: setup{enrolled: true, active: true}, args: installArgs, wantOut: "--upgrade",
			check: func(t *testing.T, e *installEnv) { assertAgent(t, e, "old"); assertNoCall(t, e, "stop") }},
		{name: "enrolled host with --skip-if-enrolled", setup: setup{enrolled: true, active: true},
			args: append([]string{"--skip-if-enrolled"}, installArgs...), wantOK: true, wantOut: "nothing was changed",
			check: func(t *testing.T, e *installEnv) { assertAgent(t, e, "old"); assertNoCall(t, e, "stop") }},
		{name: "tampered binary is not installed", setup: setup{tamper: "binary"}, args: installArgs, wantOut: "checksum mismatch",
			check: func(t *testing.T, e *installEnv) {
				if exists(e.agent) {
					t.Fatal("binary installed")
				}
			}},
		{name: "bad signature is not installed", setup: setup{tamper: "signature"}, args: installArgs, wantOut: "signature verification of SHA256SUMS failed",
			check: func(t *testing.T, e *installEnv) {
				if exists(e.agent) {
					t.Fatal("binary installed")
				}
			}},

		{name: "upgrade requires enrollment", args: []string{"--upgrade"}, wantOut: "not enrolled"},
		{name: "upgrade replaces the binary and keeps the identity", setup: setup{enrolled: true, active: true}, args: []string{"--upgrade"},
			wantOK: true, wantOut: "upgraded to v1.0.0",
			check: func(t *testing.T, e *installEnv) {
				assertAgent(t, e, "new")
				assertFile(t, e.state, "active", true)
				assertFile(t, e.state, "agent.log", false) // no enrollment
				if !exists(e.identity) {
					t.Fatal("identity removed")
				}
			}},
		{name: "upgrade to the installed version changes nothing", setup: setup{enrolled: true, active: true},
			env: map[string]string{"INSTALLED": "new"}, args: []string{"--upgrade"}, wantOK: true, wantOut: "already installed",
			check: func(t *testing.T, e *installEnv) { assertNoCall(t, e, "stop") }},
		{name: "failed upgrade restores the previous agent", setup: setup{enrolled: true, active: true},
			env: map[string]string{"AGENT_DIES": "1"}, args: []string{"--upgrade"}, wantOut: "previous version restored",
			check: func(t *testing.T, e *installEnv) {
				assertAgent(t, e, "old")
				assertFile(t, e.state, "active", true)
			}},

		{name: "uninstall keeps configuration and identity", setup: setup{enrolled: true, active: true}, args: []string{"--uninstall"},
			wantOK: true, wantOut: "Use --purge",
			check: func(t *testing.T, e *installEnv) {
				if exists(e.agent) || exists(e.unit) {
					t.Fatal("binary or unit left behind")
				}
				assertFile(t, e.state, "active", false)
				if !exists(e.identity) || !exists(filepath.Join(e.config, "agent.json")) {
					t.Fatal("configuration or identity removed without --purge")
				}
			}},
		{name: "uninstall --purge keeps workloads and panel releases", setup: setup{enrolled: true, active: true, workload: true},
			args: []string{"--uninstall", "--purge"}, wantOK: true, wantOut: "kept workload data",
			check: func(t *testing.T, e *installEnv) {
				for _, p := range []string{e.identity, filepath.Join(e.sdir, "agent.key"), filepath.Join(e.sdir, "pacman-db"),
					filepath.Join(e.config, "agent.json"), filepath.Join(e.root, "dropin-AGENT_DROPINS"), filepath.Join(e.root, "dropin-AGENT_CACHES")} {
					if exists(p) {
						t.Fatalf("%s not purged", p)
					}
				}
				for _, p := range []string{filepath.Join(e.sdir, "compose", "web", "compose.yaml"), filepath.Join(e.sdir, "releases", "release.pub"),
					filepath.Join(e.config, "panel.json")} {
					if !exists(p) {
						t.Fatalf("%s removed", p)
					}
				}
			}},
		{name: "uninstall refuses during a pending firewall rollback", setup: setup{enrolled: true, active: true,
			units: "zenitdeck-fw-rollback-apply-1.timer loaded active waiting\n"}, args: []string{"--uninstall"}, wantOut: "firewall change",
			check: func(t *testing.T, e *installEnv) { assertAgent(t, e, "old"); assertFile(t, e.state, "active", true) }},
		{name: "uninstall on a clean host", args: []string{"--uninstall", "--purge"}, wantOK: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := tt.panelURL
			if url == "" {
				url = "https://deck.example.org"
			}
			e := newInstallEnv(t, url)
			s := tt.setup
			switch s.osRelease {
			case "":
			case "-":
				_ = os.Remove(e.osRelease)
			default:
				mustWrite(t, e.osRelease, s.osRelease, 0o644)
			}
			if s.enrolled {
				agent := oldAgentScript
				if tt.env["INSTALLED"] == "new" {
					agent = newAgentScript
				}
				mustWrite(t, e.agent, agent, 0o755)
				mustWrite(t, e.unit, "[Unit]\n", 0o644)
				mustWrite(t, e.identity, "{}", 0o600)
				mustWrite(t, filepath.Join(e.sdir, "agent.key"), "k", 0o600)
				mustWrite(t, filepath.Join(e.sdir, "pacman-db", "x"), "x", 0o600)
				mustWrite(t, filepath.Join(e.config, "agent.json"), "{}", 0o600)
				mustWrite(t, filepath.Join(e.root, "dropin-AGENT_DROPINS"), "x", 0o644)
				mustWrite(t, filepath.Join(e.root, "dropin-AGENT_CACHES", "x"), "x", 0o644)
				mustWrite(t, filepath.Join(e.state, "enabled"), "", 0o644)
			}
			if s.active {
				mustWrite(t, filepath.Join(e.state, "active"), "", 0o644)
			}
			if s.workload {
				mustWrite(t, filepath.Join(e.sdir, "compose", "web", "compose.yaml"), "services: {}\n", 0o644)
				mustWrite(t, filepath.Join(e.sdir, "releases", "release.pub"), "k", 0o644)
				mustWrite(t, filepath.Join(e.config, "panel.json"), "{}", 0o640)
			}
			if s.units != "" {
				mustWrite(t, filepath.Join(e.state, "units"), s.units, 0o644)
			}
			switch s.tamper {
			case "binary":
				mustWrite(t, filepath.Join(e.serve, "zenitdeck-agent-linux-amd64"), "#!/bin/sh\necho evil\n", 0o644)
			case "signature":
				mustWrite(t, filepath.Join(e.serve, "SHA256SUMS.sig"), strings.Repeat("x", 64), 0o644)
			}
			out, err := e.run(t, tt.env, tt.args...)
			if (err == nil) != tt.wantOK {
				t.Fatalf("err = %v, want ok %v\n%s", err, tt.wantOK, out)
			}
			if !strings.Contains(out, tt.wantOut) {
				t.Fatalf("output lacks %q:\n%s", tt.wantOut, out)
			}
			if tt.check != nil {
				tt.check(t, e)
			}
		})
	}
}

func assertAgent(t *testing.T, e *installEnv, want string) {
	t.Helper()
	b, err := os.ReadFile(e.agent)
	if err != nil {
		t.Fatalf("agent binary: %v", err)
	}
	got := map[string]string{oldAgentScript: "old", newAgentScript: "new"}[string(b)]
	if got != want {
		t.Fatalf("installed agent is %q, want %s", got, want)
	}
}

func assertFile(t *testing.T, dir, name string, want bool) {
	t.Helper()
	if got := exists(filepath.Join(dir, name)); got != want {
		t.Fatalf("%s exists = %v, want %v", name, got, want)
	}
}

func assertNoCall(t *testing.T, e *installEnv, verb string) {
	t.Helper()
	log, _ := os.ReadFile(filepath.Join(e.state, "systemctl.log"))
	for _, line := range strings.Split(string(log), "\n") {
		if strings.HasPrefix(line, verb+" ") {
			t.Fatalf("unexpected systemctl %s:\n%s", verb, log)
		}
	}
}

// TestInstallScriptLint checks the rendered script with bash -n and,
// if installed, shellcheck.
func TestInstallScriptLint(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	script := renderInstallScript(t, InstallScriptData{PanelURL: "https://deck.example.org", Version: "1.0.0",
		PublicKeyPEM: "-----BEGIN PUBLIC KEY-----\nMCowBQYDK2VwAyEA\n-----END PUBLIC KEY-----"})
	cmd := exec.Command(bash, "-n")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bash -n: %v\n%s", err, out)
	}
	sc, err := exec.LookPath("shellcheck")
	if err != nil {
		t.Skip("shellcheck not installed")
	}
	cmd = exec.Command(sc, "-s", "bash", "-")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("shellcheck: %v\n%s", err, out)
	}
}
