package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// stubs replace the system commands the installer calls. systemctl logs its
// arguments; the downloaded "agent" logs its arguments and token and exits
// with $ENROLL_EXIT.
var installStubs = map[string]string{
	"id":        "echo 0",
	"uname":     "echo x86_64",
	"openssl":   "exit 0",
	"sha256sum": `echo "fakehash  $1"`,
	"systemctl": `echo "$*" >>"$STATE/systemctl.log"
if [ "$1" = is-active ]; then [ -e "$STATE/active" ]; exit; fi
if [ "$1" = stop ]; then rm -f "$STATE/active"; fi
if [ "$1" = start ] || [ "$1 $2" = "enable --now" ]; then touch "$STATE/active"; fi
exit 0`,
	"install": `src="" dst=""
while [ $# -gt 0 ]; do case "$1" in -m|-o|-g) shift 2 ;; *) if [ -z "$src" ]; then src="$1"; else dst="$1"; fi; shift ;; esac; done
cp "$src" "$dst" && chmod 0755 "$dst"`,
	"curl": `out="" url=""
while [ $# -gt 0 ]; do case "$1" in -o) out="$2"; shift 2 ;; --proto|--retry) shift 2 ;; -*) shift ;; *) url="$1"; shift ;; esac; done
case "$url" in
*/SHA256SUMS) echo "fakehash  zenitdeck-agent-linux-amd64" >"$out" ;;
*/SHA256SUMS.sig) echo sig >"$out" ;;
*) printf '#!/bin/sh\necho "new $* token=$ZENITDECK_ENROLL_TOKEN" >>"$STATE/agent.log"\nexit "$ENROLL_EXIT"\n' >"$out" ;;
esac`,
}

// TestInstallScriptRun runs the generated installer with stubbed system
// commands and temporary paths.
func TestInstallScriptRun(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	pub := releasePubPEM(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "release.pub"), pub, 0o600); err != nil {
		t.Fatal(err)
	}
	h := InstallScriptHandler(InstallScriptOptions{PanelURL: "https://deck.example.org", ReleasesDir: dir, AgentVersion: "1.0.0"}, discard)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/install.sh", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("install.sh: %d", rec.Code)
	}
	script := rec.Body.String()

	const token = "zdt_abcdefghijklmnopqrstuvwxyz"
	const oldAgent = "#!/bin/sh\necho old\n"
	tests := []struct {
		name        string
		enrolled    bool
		active      bool
		force       bool
		tokenInEnv  bool // ZENITDECK_ENROLL_TOKEN instead of --token
		enrollExit  int
		wantOK      bool
		wantAgent   string // "old" or "new" binary installed afterwards
		wantActive  bool
		wantStopped bool
		wantEnroll  string // expected agent.log content, "" for no call
	}{
		{name: "enrolled host without --force is left alone", enrolled: true, active: true,
			wantAgent: "old", wantActive: true},
		{name: "re-enrollment with --force", enrolled: true, active: true, force: true, wantOK: true,
			wantAgent: "new", wantActive: true, wantStopped: true,
			wantEnroll: "new enroll --panel https://deck.example.org --ca sha256:" + strings.Repeat("a", 64) + " --force token=" + token},
		{name: "failed re-enrollment restores the previous agent", enrolled: true, active: true, force: true, enrollExit: 1,
			wantAgent: "old", wantActive: true, wantStopped: true,
			wantEnroll: "new enroll --panel https://deck.example.org --ca sha256:" + strings.Repeat("a", 64) + " --force token=" + token},
		{name: "fresh install", wantOK: true, wantAgent: "new", wantActive: true,
			wantEnroll: "new enroll --panel https://deck.example.org --ca sha256:" + strings.Repeat("a", 64) + " token=" + token},
		{name: "verified install with the token in the environment", tokenInEnv: true, wantOK: true, wantAgent: "new", wantActive: true,
			wantEnroll: "new enroll --panel https://deck.example.org --ca sha256:" + strings.Repeat("a", 64) + " token=" + token},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			state := filepath.Join(root, "state")
			stubs := filepath.Join(root, "stubs")
			for _, d := range []string{state, stubs, filepath.Join(root, "bin"), filepath.Join(root, "unit"), filepath.Join(root, "lib")} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for name, body := range installStubs {
				if err := os.WriteFile(filepath.Join(stubs, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			agentPath := filepath.Join(root, "bin", "zenitdeck-agent")
			identity := filepath.Join(root, "lib", "identity.json")
			if tt.enrolled {
				if err := os.WriteFile(agentPath, []byte(oldAgent), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(identity, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tt.active {
				if err := os.WriteFile(filepath.Join(state, "active"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			s := script
			for old, repl := range map[string]string{
				"INSTALL_PATH=/usr/local/bin/zenitdeck-agent\n":           "INSTALL_PATH=" + agentPath + "\n",
				"UNIT_PATH=/etc/systemd/system/zenitdeck-agent.service\n": "UNIT_PATH=" + filepath.Join(root, "unit", "zenitdeck-agent.service") + "\n",
				"IDENTITY_PATH=/var/lib/zenitdeck/identity.json\n":        "IDENTITY_PATH=" + identity + "\n",
			} {
				if !strings.Contains(s, old) {
					t.Fatalf("script lacks %q", old)
				}
				s = strings.Replace(s, old, repl, 1)
			}
			args := []string{"-s", "--", "--ca", "sha256:" + strings.Repeat("a", 64)}
			if !tt.tokenInEnv {
				args = append(args, "--token", token)
			}
			if tt.force {
				args = append(args, "--force")
			}
			cmd := exec.Command(bash, args...)
			cmd.Stdin = strings.NewReader(s)
			cmd.Env = []string{
				"PATH=" + stubs + ":" + os.Getenv("PATH"), "STATE=" + state, "ENROLL_EXIT=" + strconv.Itoa(tt.enrollExit),
				"TMPDIR=" + root,
			}
			if tt.tokenInEnv {
				cmd.Env = append(cmd.Env, "ZENITDECK_ENROLL_TOKEN="+token)
			}
			out, err := cmd.CombinedOutput()
			if (err == nil) != tt.wantOK {
				t.Fatalf("installer err = %v, want ok %v\n%s", err, tt.wantOK, out)
			}
			bin, _ := os.ReadFile(agentPath)
			if got := map[bool]string{true: "old", false: "new"}[string(bin) == oldAgent]; got != tt.wantAgent {
				t.Fatalf("installed agent is %s, want %s\n%s", got, tt.wantAgent, out)
			}
			if _, err := os.Stat(filepath.Join(state, "active")); (err == nil) != tt.wantActive {
				t.Fatalf("agent active = %v, want %v\n%s", err == nil, tt.wantActive, out)
			}
			sysLog, _ := os.ReadFile(filepath.Join(state, "systemctl.log"))
			if stopped := strings.Contains(string(sysLog), "stop zenitdeck-agent"); stopped != tt.wantStopped {
				t.Fatalf("agent stopped = %v, want %v; systemctl calls:\n%s", stopped, tt.wantStopped, sysLog)
			}
			enrollLog, _ := os.ReadFile(filepath.Join(state, "agent.log"))
			if got := strings.TrimSpace(string(enrollLog)); got != tt.wantEnroll {
				t.Fatalf("enroll call %q, want %q", got, tt.wantEnroll)
			}
		})
	}
}

// unitDirectives returns the directives of a systemd unit as "[Section] Key=Value"
// lines in file order; comments and blank lines are ignored.
func unitDirectives(t *testing.T, unit string) []string {
	t.Helper()
	var out []string
	section := ""
	for _, line := range strings.Split(unit, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";"):
			continue
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			section = line
			continue
		}
		if section == "" {
			t.Fatalf("directive outside a section: %q", line)
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("not a directive: %q", line)
		}
		out = append(out, section+" "+strings.TrimSpace(k)+"="+strings.TrimSpace(v))
	}
	return out
}

// heredoc returns the body of the heredoc started by "<<'marker'" in script.
func heredoc(t *testing.T, script, marker string) string {
	t.Helper()
	_, rest, ok := strings.Cut(script, "<<'"+marker+"'")
	if !ok {
		t.Fatalf("heredoc %s not found", marker)
	}
	// The body starts on the next line ("<<'X' || true" is allowed).
	if _, rest, ok = strings.Cut(rest, "\n"); !ok {
		t.Fatalf("heredoc %s has no body", marker)
	}
	body, _, ok := strings.Cut(rest, "\n"+marker+"\n")
	if !ok {
		t.Fatalf("heredoc %s not terminated", marker)
	}
	return body
}

// TestAgentUnitInSync keeps the unit install.sh writes identical (apart from
// comments) to the reference copy deploy/systemd/zenitdeck-agent.service,
// whose header documents the applied and omitted hardening (SECURITY.md 4.3).
func TestAgentUnitInSync(t *testing.T) {
	ref, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "systemd", "zenitdeck-agent.service"))
	if err != nil {
		t.Fatal(err)
	}
	want := unitDirectives(t, string(ref))
	got := unitDirectives(t, heredoc(t, installScriptTemplate, "ZENITDECK_UNIT"))
	if len(want) < 8 {
		t.Fatalf("reference unit has only %d directives", len(want))
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("unit in install.sh.tmpl differs from deploy/systemd/zenitdeck-agent.service\ninstall.sh:\n%s\n\nreference:\n%s",
			strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// The hardening SECURITY.md 4.3 lists as applied must be in the unit.
	for _, d := range []string{"ProtectKernelModules=yes", "ProtectClock=yes", "LockPersonality=yes", "RestrictRealtime=yes", "SystemCallArchitectures=native"} {
		if !slices.Contains(want, "[Service] "+d) {
			t.Errorf("unit lacks %s", d)
		}
	}
}

func TestUnitDirectives(t *testing.T) {
	tests := []struct {
		name string
		unit string
		want []string
	}{
		{"comments and blanks ignored", "# c\n[Unit]\n\nDescription = x\n; c\n[Service]\nType=simple\n", []string{"[Unit] Description=x", "[Service] Type=simple"}},
		{"same key in two sections", "[A]\nK=1\n[B]\nK=1\n", []string{"[A] K=1", "[B] K=1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := unitDirectives(t, tt.unit); !slices.Equal(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

// TestReleaseKeyFingerprint checks that the fingerprint the panel shows
// (CreateEnrollTokenResponse.release_key_fingerprint) is the one of the key
// embedded in the generated install.sh, and that the script prints the same
// value with --show-key.
func TestReleaseKeyFingerprint(t *testing.T) {
	pub := releasePubPEM(t)
	tests := []struct {
		name    string
		files   map[string]string
		wantErr bool
	}{
		{"valid key", map[string]string{"release.pub": string(pub)}, false},
		{"missing key", map[string]string{}, true},
		{"invalid key", map[string]string{"release.pub": "garbage"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range tt.files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			fp, err := ReleaseKeyFingerprint(dir)
			if tt.wantErr {
				if err == nil || !errors.Is(err, ErrReleaseUnavailable) {
					t.Fatalf("err = %v, want ErrReleaseUnavailable", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			if err := RenderInstallScript(&buf, InstallScriptData{PanelURL: "https://deck.example.org", Version: "1.0.0", PublicKeyPEM: mustCanonical(t, pub)}); err != nil {
				t.Fatal(err)
			}
			script := buf.String()
			block, _ := pem.Decode([]byte(heredoc(t, script, "ZENITDECK_RELEASE_KEY")))
			if block == nil {
				t.Fatal("no key embedded in install.sh")
			}
			sum := sha256.Sum256(block.Bytes)
			if want := "sha256:" + hex.EncodeToString(sum[:]); fp != want {
				t.Fatalf("fingerprint %s, embedded key has %s", fp, want)
			}
			// install.sh --show-key computes it with openssl.
			bash, berr := exec.LookPath("bash")
			_, oerr := exec.LookPath("openssl")
			if berr != nil || oerr != nil {
				t.Skip("bash or openssl not available")
			}
			path := filepath.Join(t.TempDir(), "install.sh")
			if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command(bash, path, "--show-key").CombinedOutput()
			if err != nil {
				t.Fatalf("--show-key: %v\n%s", err, out)
			}
			if got := strings.TrimSpace(string(out)); got != fp {
				t.Fatalf("install.sh --show-key printed %q, want %q", got, fp)
			}
		})
	}
}

func mustCanonical(t *testing.T, pub []byte) string {
	t.Helper()
	s, err := ParseReleasePublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
