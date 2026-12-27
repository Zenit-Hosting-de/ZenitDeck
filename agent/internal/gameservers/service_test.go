package gameservers

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/proto/gamecatalog"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// fakeSystem simulates useradd/userdel/systemctl/steamcmd.
type fakeSystem struct {
	mu       sync.Mutex
	t        *testing.T
	users    map[string]bool
	units    map[string]string // unit -> ActiveState
	cmds     []Command
	build    string
	failNext string
}

func newFakeSystem(t *testing.T) *fakeSystem {
	return &fakeSystem{t: t, users: map[string]bool{}, units: map[string]string{}, build: "100"}
}

func (f *fakeSystem) lookup(name string) (int, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.users[name] {
		return 0, 0, errors.New("unknown user")
	}
	return os.Getuid(), os.Getgid(), nil
}

func (f *fakeSystem) commands(base string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.cmds {
		if filepath.Base(c.Path) == base {
			out = append(out, strings.Join(c.Args, " "))
		}
	}
	return out
}

func (f *fakeSystem) Run(_ context.Context, c Command) (Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, c)
	base := filepath.Base(c.Path)
	if f.failNext != "" && f.failNext == base {
		f.failNext = ""
		return Result{ExitCode: 1, Output: base + " failed"}, nil
	}
	switch base {
	case "useradd":
		f.users[c.Args[len(c.Args)-1]] = true
	case "userdel":
		delete(f.users, c.Args[len(c.Args)-1])
	case "systemctl":
		switch c.Args[0] {
		case "show":
			st, ok := f.units[c.Args[1]]
			if !ok {
				return Result{Output: "LoadState=not-found\nActiveState=inactive\nSubState=dead\nActiveEnterTimestamp=\n"}, nil
			}
			sub := "dead"
			if st == "active" {
				sub = "running"
			}
			return Result{Output: fmt.Sprintf("LoadState=loaded\nActiveState=%s\nSubState=%s\nActiveEnterTimestamp=Tue 2026-12-01 10:00:00 UTC\n", st, sub)}, nil
		case "enable":
			f.units[c.Args[1]] = "inactive"
		case "start", "restart":
			f.units[c.Args[1]] = "active"
		case "stop":
			f.units[c.Args[1]] = "inactive"
		case "disable":
			delete(f.units, c.Args[len(c.Args)-1])
		}
	case "steamcmd":
		if c.Credential == nil || c.Credential.UID == 0 && os.Getuid() != 0 {
			f.t.Errorf("steamcmd without credential")
		}
		i := slices.Index(c.Args, "+force_install_dir")
		if i >= 0 {
			dir := c.Args[i+1]
			app := c.Args[slices.Index(c.Args, "+app_update")+1]
			_ = os.MkdirAll(filepath.Join(dir, "steamapps"), 0o755)
			acf := fmt.Sprintf("\"AppState\"\n{\n\"appid\" \"%s\"\n\"buildid\" \"%s\"\n}\n", app, f.build)
			_ = os.WriteFile(filepath.Join(dir, "steamapps", "appmanifest_"+app+".acf"), []byte(acf), 0o644)
			if c.Output != nil {
				_, _ = io.WriteString(c.Output, "Update state (0x61) downloading, progress: 50.00\nSuccess! App fully installed.\n")
			}
			return Result{Output: "Success! App '" + app + "' fully installed."}, nil
		}
		if j := slices.Index(c.Args, "+app_info_print"); j >= 0 {
			return Result{Output: strings.ReplaceAll(appInfoOutput, "896660", c.Args[j+1])}, nil
		}
	}
	return Result{}, nil
}

// fakeHTTP serves fixed URLs.
type fakeHTTP map[string][]byte

func (f fakeHTTP) Do(req *http.Request) (*http.Response, error) {
	b, ok := f[req.URL.String()]
	if !ok {
		return &http.Response{StatusCode: 404, Status: "404 Not Found", Body: io.NopCloser(strings.NewReader(""))}, nil
	}
	return &http.Response{StatusCode: 200, Status: "200 OK", Body: io.NopCloser(bytes.NewReader(b))}, nil
}

func sha1hex(b []byte) string {
	s := sha1.Sum(b) //nolint:gosec
	return hex.EncodeToString(s[:])
}

const manifestURL = "https://piston-meta.mojang.com/mc/game/version_manifest_v2.json"

func minecraftHTTP(jar []byte, tamperJar, tamperVersion bool) fakeHTTP {
	jarURL := "https://piston-data.mojang.com/v1/objects/abc/server.jar"
	jarSum := sha1hex(jar)
	if tamperJar {
		jarSum = sha1hex([]byte("other"))
	}
	vdoc := []byte(fmt.Sprintf(`{"downloads":{"server":{"sha1":"%s","size":%d,"url":"%s"}}}`, jarSum, len(jar), jarURL))
	vURL := "https://piston-meta.mojang.com/v1/packages/x/1.21.4.json"
	vSum := sha1hex(vdoc)
	if tamperVersion {
		vSum = sha1hex([]byte("x"))
	}
	man := fmt.Sprintf(`{"latest":{"release":"1.21.5"},"versions":[{"id":"1.21.4","type":"release","url":"%s","sha1":"%s"},
{"id":"1.21.5","type":"release","url":"https://evil.example/1.21.5.json","sha1":"%s"}]}`, vURL, vSum, vSum)
	return fakeHTTP{manifestURL: []byte(man), vURL: vdoc, jarURL: jar}
}

type fakeRCON struct {
	mu    sync.Mutex
	calls []string
	reply string
	err   error
}

func (f *fakeRCON) Exec(_ context.Context, port int, pw, cmd string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("%d %s %s", port, pw, cmd))
	return f.reply, f.err
}

type env struct {
	svc  *Service
	sys  *fakeSystem
	rcon *fakeRCON
	cfg  Config
}

func newEnv(t *testing.T, httpDoer HTTPDoer) *env {
	t.Helper()
	dir := t.TempDir()
	cfg := Config{
		Root: filepath.Join(dir, "srv"), StateDir: filepath.Join(dir, "state"), UnitDir: filepath.Join(dir, "units"),
		ConsoleDir: filepath.Join(dir, "run"), SteamCMDPath: "/usr/games/steamcmd", JavaPath: "/usr/bin/java", MaxInstances: 3,
	}
	if err := os.MkdirAll(cfg.UnitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sys := newFakeSystem(t)
	rc := &fakeRCON{reply: "There are 3 of a max of 20 players online: a, b, c"}
	if httpDoer == nil {
		httpDoer = minecraftHTTP([]byte("JAR"), false, false)
	}
	svc, err := New(cfg, Options{Runner: sys, Users: sys.lookup, RCON: rc, WebRCON: rc, AllowRootUser: true,
		Minecraft: &MinecraftSource{HTTP: httpDoer, MaxBytes: 1 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	return &env{svc: svc, sys: sys, rcon: rc, cfg: svc.Config()}
}

func noProgress(string) {}

func TestInstallSteamLifecycle(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	res, err := e.svc.Install(ctx, &agentv1.GameserverInstall{InstanceId: "vh1", TemplateId: "valheim",
		Settings: map[string]string{"server_name": "My Vikings", "server_password": "geheim1"}, Start: true}, noProgress)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	inst := res.GetInstance()
	if inst.GetState() != agentv1.GameserverRunState_GAMESERVER_RUN_STATE_RUNNING || inst.GetInstalledBuild() != "100" {
		t.Fatalf("instance = %v", inst)
	}
	if _, ok := inst.GetSettings()["server_password"]; ok || !slices.Contains(inst.GetSecretKeys(), "server_password") {
		t.Fatalf("secret leaked or missing: %v %v", inst.GetSettings(), inst.GetSecretKeys())
	}
	ua := e.sys.commands("useradd")
	if len(ua) != 1 || !strings.Contains(ua[0], "--system") || !strings.HasSuffix(ua[0], "zd-gs-vh1") || !strings.Contains(ua[0], "--shell /usr/sbin/nologin") {
		t.Fatalf("useradd = %v", ua)
	}
	steam := e.sys.commands("steamcmd")
	if len(steam) != 1 || !strings.Contains(steam[0], "+force_install_dir "+filepath.Join(e.cfg.Root, "vh1", "server")+" +login anonymous +app_update 896660") {
		t.Fatalf("steamcmd = %v", steam)
	}
	unit, err := os.ReadFile(filepath.Join(e.cfg.UnitDir, "zd-gs-vh1.service"))
	if err != nil || !strings.Contains(string(unit), `"-name" "My Vikings"`) || !strings.Contains(string(unit), "NoNewPrivileges=yes") {
		t.Fatalf("unit = %s, %v", unit, err)
	}
	st, err := os.Stat(filepath.Join(e.cfg.StateDir, "vh1.json"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("state file: %v %v", st, err)
	}

	// Duplicate.
	if _, err := e.svc.Install(ctx, &agentv1.GameserverInstall{InstanceId: "vh1", TemplateId: "valheim",
		Settings: map[string]string{"server_password": "geheim1"}}, noProgress); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate install = %v", err)
	}

	// Configure: immutable rejected, mutable applied, secret kept.
	if _, err := e.svc.Configure(ctx, &agentv1.GameserverConfigure{InstanceId: "vh1", Set: map[string]string{"world_name": "Other"}}); err == nil {
		t.Fatal("immutable change accepted")
	}
	inst, err = e.svc.Configure(ctx, &agentv1.GameserverConfigure{InstanceId: "vh1", Set: map[string]string{"server_name": "Renamed"}, Restart: true})
	if err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if inst.GetSettings()["server_name"] != "Renamed" {
		t.Fatalf("settings = %v", inst.GetSettings())
	}
	unit, _ = os.ReadFile(filepath.Join(e.cfg.UnitDir, "zd-gs-vh1.service"))
	if !strings.Contains(string(unit), `"-password" "geheim1"`) {
		t.Fatalf("secret not kept in unit: %s", unit)
	}

	// Update with new build: stop, update, start.
	e.sys.build = "200"
	res, err = e.svc.Update(ctx, &agentv1.GameserverUpdate{InstanceId: "vh1", Validate: true}, noProgress)
	if err != nil || res.GetInstance().GetInstalledBuild() != "200" {
		t.Fatalf("Update = %v, %v", res, err)
	}
	sc := strings.Join(e.sys.commands("systemctl"), "|")
	if !strings.Contains(sc, "stop zd-gs-vh1.service") || !strings.HasSuffix(sc, "start zd-gs-vh1.service|show zd-gs-vh1.service --property=LoadState --property=ActiveState --property=SubState --property=ActiveEnterTimestamp") {
		t.Fatalf("systemctl sequence = %s", sc)
	}

	bi, err := e.svc.BuildInfo(ctx, "vh1")
	if err != nil || bi.GetInstalledBuild() != "200" || bi.GetLatestBuild() != "16540000" || !bi.GetUpdateAvailable() {
		t.Fatalf("BuildInfo = %v, %v", bi, err)
	}

	// Console: Valheim has none.
	if _, err := e.svc.ConsoleCommand(ctx, "vh1", "save"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("console on valheim = %v", err)
	}

	// Uninstall with data removal.
	if _, err := e.svc.Uninstall(ctx, &agentv1.GameserverUninstall{InstanceId: "vh1", RemoveData: true}, noProgress); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	for _, p := range []string{filepath.Join(e.cfg.Root, "vh1"), filepath.Join(e.cfg.UnitDir, "zd-gs-vh1.service"), filepath.Join(e.cfg.StateDir, "vh1.json")} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s still exists", p)
		}
	}
	if e.sys.users["zd-gs-vh1"] {
		t.Fatal("user not removed")
	}
	// Idempotent.
	if _, err := e.svc.Uninstall(ctx, &agentv1.GameserverUninstall{InstanceId: "vh1"}, noProgress); err != nil {
		t.Fatalf("second Uninstall: %v", err)
	}
}

func TestInstallMinecraft(t *testing.T) {
	tests := []struct {
		name          string
		version       string
		http          HTTPDoer
		wantErr       string
		wantInstalled string
	}{
		{name: "pinned", version: "1.21.4", http: minecraftHTTP([]byte("JARDATA"), false, false), wantInstalled: "1.21.4"},
		{name: "jar checksum mismatch", version: "1.21.4", http: minecraftHTTP([]byte("JARDATA"), true, false), wantErr: "SHA-1 mismatch"},
		{name: "version doc checksum mismatch", version: "1.21.4", http: minecraftHTTP([]byte("JARDATA"), false, true), wantErr: "checksum mismatch"},
		{name: "latest on foreign host", version: "latest", http: minecraftHTTP([]byte("JARDATA"), false, false), wantErr: "not allowed"},
		{name: "unknown version", version: "9.9.9", http: minecraftHTTP([]byte("JARDATA"), false, false), wantErr: "not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, tt.http)
			res, err := e.svc.Install(context.Background(), &agentv1.GameserverInstall{InstanceId: "mc", TemplateId: "minecraft-java",
				Version: tt.version, Settings: map[string]string{"eula": "true", "motd": "Hallo"}}, noProgress)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Install error = %v, want %q", err, tt.wantErr)
				}
				if _, err := os.Stat(filepath.Join(e.cfg.Root, "mc", "server", "server.jar")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("unverified jar left in place")
				}
				return
			}
			if err != nil {
				t.Fatalf("Install: %v", err)
			}
			if res.GetInstance().GetInstalledBuild() != tt.wantInstalled {
				t.Fatalf("installed = %q", res.GetInstance().GetInstalledBuild())
			}
			jar, _ := os.ReadFile(filepath.Join(e.cfg.Root, "mc", "server", "server.jar"))
			props, _ := os.ReadFile(filepath.Join(e.cfg.Root, "mc", "server", "server.properties"))
			eula, _ := os.ReadFile(filepath.Join(e.cfg.Root, "mc", "server", "eula.txt"))
			if string(jar) != "JARDATA" || !strings.Contains(string(props), "motd=Hallo\n") || !strings.Contains(string(eula), "eula=true") {
				t.Fatalf("files: jar=%q props=%q eula=%q", jar, props, eula)
			}
			// Console over RCON with the generated password; players.
			if _, err := e.svc.Control(context.Background(), "mc", "start"); err != nil {
				t.Fatal(err)
			}
			out, err := e.svc.ConsoleCommand(context.Background(), "mc", "say hi")
			if err != nil || out.GetOutput() == "" {
				t.Fatalf("ConsoleCommand = %v, %v", out, err)
			}
			if !strings.HasPrefix(e.rcon.calls[0], "25575 ") || !strings.HasSuffix(e.rcon.calls[0], " say hi") {
				t.Fatalf("rcon call = %q", e.rcon.calls[0])
			}
			inst, err := e.svc.Status(context.Background(), "mc", true)
			if err != nil || !inst.GetPlayersKnown() || inst.GetPlayersOnline() != 3 || inst.GetPlayersMax() != 20 {
				t.Fatalf("Status = %v, %v", inst, err)
			}
			bi, err := e.svc.BuildInfo(context.Background(), "mc")
			if err != nil || bi.GetUpdateAvailable() {
				t.Fatalf("pinned BuildInfo = %v, %v", bi, err)
			}
		})
	}
}

func TestConfigFileSymlinkNotFollowed(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	if _, err := e.svc.Install(ctx, &agentv1.GameserverInstall{InstanceId: "mc", TemplateId: "minecraft-java",
		Version: "1.21.4", Settings: map[string]string{"eula": "true"}}, noProgress); err != nil {
		t.Fatal(err)
	}
	// The game user replaces server.properties with a symlink to a file
	// outside the instance directory.
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	props := filepath.Join(e.cfg.Root, "mc", "server", "server.properties")
	_ = os.Remove(props)
	if err := os.Symlink(victim, props); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Configure(ctx, &agentv1.GameserverConfigure{InstanceId: "mc", Set: map[string]string{"motd": "changed"}}); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "original" {
		t.Fatalf("symlink followed: victim = %q", b)
	}
	if st, _ := os.Lstat(props); st.Mode()&os.ModeSymlink != 0 {
		t.Fatal("symlink not replaced")
	}
	// A symlinked directory component must not be followed either.
	outside := t.TempDir()
	pal := filepath.Join(e.cfg.Root, "mc", "server", "Pal")
	if err := os.Symlink(outside, pal); err != nil {
		t.Fatal(err)
	}
	ifs, err := openInstanceFS(filepath.Join(e.cfg.Root, "mc", "server"), os.Getuid(), os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	defer ifs.Close()
	if err := ifs.writeFile("Pal/x.ini", []byte("x")); err == nil {
		t.Fatal("write through symlinked directory succeeded")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("file written outside: %v", entries)
	}
}

func TestInstallLimitsAndPrerequisites(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := e.svc.Install(ctx, &agentv1.GameserverInstall{InstanceId: fmt.Sprintf("r%d", i), TemplateId: "rust"}, noProgress); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.svc.Install(ctx, &agentv1.GameserverInstall{InstanceId: "r9", TemplateId: "rust"}, noProgress); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("max instances = %v", err)
	}
	e2 := newEnv(t, nil)
	e2.svc.cfg.SteamCMDPath = ""
	if _, err := e2.svc.Install(ctx, &agentv1.GameserverInstall{InstanceId: "p", TemplateId: "palworld"}, noProgress); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("no steamcmd = %v", err)
	}
	// A left-over user is never reused silently.
	e3 := newEnv(t, nil)
	e3.sys.users["zd-gs-old"] = true
	if _, err := e3.svc.Install(ctx, &agentv1.GameserverInstall{InstanceId: "old", TemplateId: "rust"}, noProgress); !errors.Is(err, ErrExists) {
		t.Fatalf("left-over user = %v", err)
	}
	// SteamCMD failure leaves a cleanable instance.
	e4 := newEnv(t, nil)
	e4.sys.failNext = "steamcmd"
	if _, err := e4.svc.Install(ctx, &agentv1.GameserverInstall{InstanceId: "f", TemplateId: "rust"}, noProgress); err == nil {
		t.Fatal("failed steamcmd accepted")
	}
	inst, err := e4.svc.Status(ctx, "f", false)
	if err != nil || inst.GetState() != agentv1.GameserverRunState_GAMESERVER_RUN_STATE_NOT_INSTALLED {
		t.Fatalf("status after failed install = %v, %v", inst, err)
	}
	if _, err := e4.svc.Control(ctx, "f", "start"); err == nil {
		t.Fatal("start of incomplete instance accepted")
	}
	if _, err := e4.svc.Uninstall(ctx, &agentv1.GameserverUninstall{InstanceId: "f", RemoveData: true}, noProgress); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
}

func TestValidateAction(t *testing.T) {
	e := newEnv(t, nil)
	long := strings.Repeat("a", 600)
	tests := []struct {
		name string
		a    *agentv1.GameserverAction
		ok   bool
	}{
		{"install ok", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Install{Install: &agentv1.GameserverInstall{InstanceId: "a", TemplateId: "rust"}}}, true},
		{"install unknown template", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Install{Install: &agentv1.GameserverInstall{InstanceId: "a", TemplateId: "doom"}}}, false},
		{"install path id", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Install{Install: &agentv1.GameserverInstall{InstanceId: "../etc", TemplateId: "rust"}}}, false},
		{"install injected setting", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Install{Install: &agentv1.GameserverInstall{InstanceId: "a", TemplateId: "rust",
			Settings: map[string]string{"server_name": "x\" +rcon.password \"y"}}}}, false},
		{"install unknown setting", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Install{Install: &agentv1.GameserverInstall{InstanceId: "a", TemplateId: "rust",
			Settings: map[string]string{"exec": "x"}}}}, false},
		{"install bad version", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Install{Install: &agentv1.GameserverInstall{InstanceId: "a", TemplateId: "rust", Version: "+quit"}}}, false},
		{"console ok", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_ConsoleCommand{ConsoleCommand: &agentv1.GameserverConsoleCommand{InstanceId: "a", Command: "say hi"}}}, true},
		{"console newline", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_ConsoleCommand{ConsoleCommand: &agentv1.GameserverConsoleCommand{InstanceId: "a", Command: "say\nstop"}}}, false},
		{"console too long", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_ConsoleCommand{ConsoleCommand: &agentv1.GameserverConsoleCommand{InstanceId: "a", Command: long}}}, false},
		{"configure empty", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Configure{Configure: &agentv1.GameserverConfigure{InstanceId: "a"}}}, false},
		{"console attach tail", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Console{Console: &agentv1.GameserverConsoleAttach{InstanceId: "a", TailLines: 5000}}}, false},
		{"list", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_List{List: &agentv1.GameserverListInstances{}}}, true},
		{"empty", &agentv1.GameserverAction{}, false},
		{"start upper", &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Start{Start: &agentv1.GameserverStart{InstanceId: "A"}}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := e.svc.ValidateAction(tt.a); (err == nil) != tt.ok {
				t.Fatalf("ValidateAction = %v, want ok=%v", err, tt.ok)
			}
		})
	}
}

func TestParsePlayers(t *testing.T) {
	cat, _ := gamecatalog.Builtin()
	mc, _ := cat.Get("minecraft-java")
	pw, _ := cat.Get("palworld")
	rust, _ := cat.Get("rust")
	tests := []struct {
		name     string
		tpl      *gamecatalog.Template
		settings map[string]string
		out      string
		on, max  uint32
		ok       bool
	}{
		{"minecraft", mc, nil, "There are 2 of a max of 10 players online: a, b", 2, 10, true},
		{"minecraft garbage", mc, nil, "Unknown command", 0, 0, false},
		{"palworld", pw, map[string]string{"max_players": "16"}, "name,playeruid,steamid\nA,1,2\nB,3,4\n", 2, 16, true},
		{"palworld empty", pw, map[string]string{"max_players": "16"}, "name,playeruid,steamid\n", 0, 16, true},
		{"rust", rust, nil, `{"Hostname":"x","Players":5,"MaxPlayers":50}`, 5, 50, true},
		{"rust bad json", rust, nil, `nope`, 0, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			on, mx, ok := parsePlayers(tt.tpl, tt.settings, tt.out)
			if on != tt.on || mx != tt.max || ok != tt.ok {
				t.Fatalf("parsePlayers = %d %d %v", on, mx, ok)
			}
		})
	}
}

func TestParseShow(t *testing.T) {
	tests := []struct {
		out  string
		want agentv1.GameserverRunState
	}{
		{"LoadState=loaded\nActiveState=active\nSubState=running\nActiveEnterTimestamp=@1700000000\n", agentv1.GameserverRunState_GAMESERVER_RUN_STATE_RUNNING},
		{"LoadState=loaded\nActiveState=failed\nSubState=failed\n", agentv1.GameserverRunState_GAMESERVER_RUN_STATE_FAILED},
		{"LoadState=loaded\nActiveState=activating\n", agentv1.GameserverRunState_GAMESERVER_RUN_STATE_STARTING},
		{"LoadState=loaded\nActiveState=deactivating\n", agentv1.GameserverRunState_GAMESERVER_RUN_STATE_STOPPING},
		{"LoadState=loaded\nActiveState=inactive\n", agentv1.GameserverRunState_GAMESERVER_RUN_STATE_STOPPED},
		{"LoadState=not-found\nActiveState=inactive\n", agentv1.GameserverRunState_GAMESERVER_RUN_STATE_NOT_INSTALLED},
	}
	for _, tt := range tests {
		if got := runState(parseShow(tt.out)); got != tt.want {
			t.Errorf("runState(%q) = %v, want %v", tt.out, got, tt.want)
		}
	}
	if u := parseShow("ActiveEnterTimestamp=@1700000000"); u.since.Unix() != 1700000000 {
		t.Errorf("unix timestamp = %v", u.since)
	}
	if u := parseShow("ActiveEnterTimestamp=Tue 2026-12-01 10:00:00 UTC"); u.since.IsZero() {
		t.Error("text timestamp not parsed")
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name string
		mod  func(c *Config)
		ok   bool
	}{
		{"defaults", func(*Config) {}, true},
		{"relative root", func(c *Config) { c.Root = "srv" }, false},
		{"root slash", func(c *Config) { c.Root = "/" }, false},
		{"console in root", func(c *Config) { c.ConsoleDir = DefaultRoot + "/fifo" }, false},
		{"relative steamcmd", func(c *Config) { c.SteamCMDPath = "steamcmd" }, false},
		{"command bytes", func(c *Config) { c.MaxCommandBytes = 1 }, false},
		{"root equals state", func(c *Config) { c.StateDir = c.Root }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Config{}.WithDefaults()
			tt.mod(&c)
			if err := c.Validate(); (err == nil) != tt.ok {
				t.Fatalf("Validate = %v", err)
			}
		})
	}
}

func TestSecretEnvUsesEnvironmentFile(t *testing.T) {
	dir := t.TempDir()
	tplDir := filepath.Join(dir, "templates")
	if err := os.MkdirAll(tplDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tpl := `{
  "id": "custom-secret",
  "name": "Custom Secret",
  "revision": 1,
  "installer": "steamcmd",
  "steam": {"app_id": 1234},
  "default_version": "public",
  "settings": [
    {"key": "api_cred", "label": "API cred", "type": "secret", "min_length": 6, "max_length": 64},
    {"key": "plain_val", "label": "Plain", "type": "string", "default": "tok123", "min_length": 1, "max_length": 64}
  ],
  "ports": [],
  "console": {"type": "none"},
  "start": {
    "command": "{{install_dir}}/run",
    "args": [],
    "env": {
      "MY_CUSTOM_ENV": "prefix-{{api_cred}}",
      "API_TOKEN": "{{plain_val}}",
      "PUBLIC_FLAG": "yes"
    },
    "stop_signal": "SIGTERM",
    "stop_timeout_seconds": 30
  },
  "config_files": []
}`
	if err := os.WriteFile(filepath.Join(tplDir, "custom-secret.json"), []byte(tpl), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Root: filepath.Join(dir, "srv"), StateDir: filepath.Join(dir, "state"), UnitDir: filepath.Join(dir, "units"),
		ConsoleDir: filepath.Join(dir, "run"), TemplateDir: tplDir, SteamCMDPath: "/usr/games/steamcmd", MaxInstances: 3,
	}
	if err := os.MkdirAll(cfg.UnitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sys := newFakeSystem(t)
	svc, err := New(cfg, Options{Runner: sys, Users: sys.lookup, AllowRootUser: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := svc.Install(ctx, &agentv1.GameserverInstall{
		InstanceId: "sec", TemplateId: "custom-secret",
		Settings: map[string]string{"api_cred": "s3cr3tval"},
	}, noProgress); err != nil {
		t.Fatalf("Install: %v", err)
	}

	unitPath := filepath.Join(cfg.UnitDir, "zd-gs-sec.service")
	envPath := filepath.Join(cfg.StateDir, "sec.env")
	unit, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(unit), "s3cr3tval") || strings.Contains(string(unit), "tok123") {
		t.Fatalf("secret leaked into unit file:\n%s", unit)
	}
	if !strings.Contains(string(unit), `Environment="PUBLIC_FLAG=yes"`) {
		t.Fatalf("public env missing from unit:\n%s", unit)
	}
	if !strings.Contains(string(unit), "EnvironmentFile="+envPath+"\n") {
		t.Fatalf("EnvironmentFile directive missing from unit:\n%s", unit)
	}
	dirInfo, err := os.Stat(cfg.StateDir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("state dir mode = %v, %v; want 0700", dirInfo, err)
	}
	envInfo, err := os.Stat(envPath)
	if err != nil || envInfo.Mode().Perm() != 0o600 {
		t.Fatalf("env file mode = %v, %v; want 0600", envInfo, err)
	}
	envData, _ := os.ReadFile(envPath)
	if !strings.Contains(string(envData), `MY_CUSTOM_ENV="prefix-s3cr3tval"`) || !strings.Contains(string(envData), `API_TOKEN="tok123"`) || strings.Contains(string(envData), "PUBLIC_FLAG") {
		t.Fatalf("unexpected env file:\n%s", envData)
	}

	// Configure updates secret env file.
	if _, err := svc.Configure(ctx, &agentv1.GameserverConfigure{InstanceId: "sec", Set: map[string]string{"api_cred": "rot4t3d"}}); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	envData, _ = os.ReadFile(envPath)
	if !strings.Contains(string(envData), `MY_CUSTOM_ENV="prefix-rot4t3d"`) {
		t.Fatalf("env file not updated:\n%s", envData)
	}

	// Uninstall cleans up env file even when RemoveData is false.
	if _, err := svc.Uninstall(ctx, &agentv1.GameserverUninstall{InstanceId: "sec", RemoveData: false}, noProgress); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if _, err := os.Lstat(envPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("env file still exists after uninstall: %v", err)
	}
}
