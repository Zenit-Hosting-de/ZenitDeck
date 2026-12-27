package setup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
)

func TestRenderConfig(t *testing.T) {
	tests := []struct {
		name    string
		opts    InitOptions
		wantErr string
		check   func(t *testing.T, c minimalConfig)
	}{
		{name: "defaults", opts: InitOptions{PublicURL: "https://deck.example.org/"}, check: func(t *testing.T, c minimalConfig) {
			if c.PublicURL != "https://deck.example.org" || c.HTTP.Listen != ":8080" || c.HTTP.Insecure {
				t.Errorf("http: %+v url %q", c.HTTP, c.PublicURL)
			}
			if c.Agent.Endpoint != "deck.example.org:8443" || len(c.Agent.Hostnames) != 1 || c.Agent.Hostnames[0] != "deck.example.org" {
				t.Errorf("agent: %+v", c.Agent)
			}
			if c.Secrets.MasterKeyFile != "/etc/zenitdeck/master.key" || c.ReleasesDir != DefaultReleasesDir {
				t.Errorf("paths: %+v %s", c.Secrets, c.ReleasesDir)
			}
		}},
		{name: "behind proxy", opts: InitOptions{PublicURL: "https://deck.example.org", BehindProxy: true}, check: func(t *testing.T, c minimalConfig) {
			if c.HTTP.Listen != "127.0.0.1:8080" || !c.HTTP.Insecure || len(c.HTTP.TrustedProxies) != 2 {
				t.Errorf("http: %+v", c.HTTP)
			}
		}},
		{name: "own certificate and endpoint", opts: InitOptions{PublicURL: "https://deck.example.org", TLSCertFile: "/etc/zenitdeck/tls/fullchain.pem",
			TLSKeyFile: "/etc/zenitdeck/tls/privkey.pem", AgentEndpoint: "agents.example.org:9443", AgentListen: "[::]:9443"},
			check: func(t *testing.T, c minimalConfig) {
				if c.HTTP.TLSCertFile == "" || c.Agent.Endpoint != "agents.example.org:9443" || c.Agent.Hostnames[0] != "agents.example.org" || c.Agent.Listen != "[::]:9443" {
					t.Errorf("%+v %+v", c.HTTP, c.Agent)
				}
			}},
		{name: "IPv6 public host", opts: InitOptions{PublicURL: "https://[2001:db8::1]"}, check: func(t *testing.T, c minimalConfig) {
			if c.Agent.Endpoint != "[2001:db8::1]:8443" || c.Agent.Hostnames[0] != "2001:db8::1" {
				t.Errorf("agent: %+v", c.Agent)
			}
		}},
		{name: "plain http refused", opts: InitOptions{PublicURL: "http://deck.example.org"}, wantErr: "https URL"},
		{name: "path refused", opts: InitOptions{PublicURL: "https://deck.example.org/panel"}, wantErr: "without path"},
		{name: "relative refused", opts: InitOptions{PublicURL: "deck.example.org"}, wantErr: "https URL"},
		{name: "credentials refused", opts: InitOptions{PublicURL: "https://u:p@deck.example.org"}, wantErr: "https URL"},
		{name: "cert without key", opts: InitOptions{PublicURL: "https://deck.example.org", TLSCertFile: "/x.pem"}, wantErr: "together"},
		{name: "proxy and cert", opts: InitOptions{PublicURL: "https://deck.example.org", BehindProxy: true, TLSCertFile: "/a", TLSKeyFile: "/b"}, wantErr: "reverse proxy"},
		{name: "proxy on public interface", opts: InitOptions{PublicURL: "https://deck.example.org", BehindProxy: true, HTTPListen: ":8080"}, wantErr: "loopback"},
		{name: "bad agent listen", opts: InitOptions{PublicURL: "https://deck.example.org", AgentListen: "8443"}, wantErr: "host:port"},
		{name: "bad agent endpoint", opts: InitOptions{PublicURL: "https://deck.example.org", AgentEndpoint: "agents.example.org"}, wantErr: "host:port"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := RenderConfig(tt.opts)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var c minimalConfig
			if err := json.Unmarshal(data, &c); err != nil {
				t.Fatal(err)
			}
			tt.check(t, c)
		})
	}
}

func TestRenderEnv(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		name, url, want, wantErr string
	}{
		{"with url", "postgres://zenitdeck:pw@db/zenitdeck?sslmode=verify-full", "\nZENITDECK_DATABASE_URL=postgres://zenitdeck:pw@db/zenitdeck?sslmode=verify-full\n", ""},
		{"placeholder", "", "REQUIRED", ""},
		{"newline injection", "postgres://db\nZENITDECK_MASTER_KEY=x", "", "single line"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, err := RenderEnv(tt.url, now)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil || !strings.Contains(string(b), tt.want) || !strings.Contains(string(b), "2026-01-02T03:04:05Z") {
				t.Fatalf("%v\n%s", err, b)
			}
		})
	}
}

func TestInit(t *testing.T) {
	dir := t.TempDir()
	o := InitOptions{
		ConfigPath:    filepath.Join(dir, "etc", "panel.json"),
		ReleasesDir:   filepath.Join(dir, "lib", "releases"),
		PublicURL:     "https://deck.example.org",
		DatabaseURL:   "postgres://zenitdeck@127.0.0.1/zenitdeck",
		ConfigOwner:   NoOwner,
		ReleasesOwner: NoOwner,
	}
	steps, err := Init(o)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		if !s.Created {
			t.Errorf("first run kept %s", s.Path)
		}
	}
	modes := map[string]os.FileMode{
		filepath.Join(dir, "etc"):               ConfigDirMode,
		filepath.Join(dir, "etc", "panel.json"): ConfigFileMode,
		filepath.Join(dir, "etc", "panel.env"):  SecretFileMode,
		filepath.Join(dir, "etc", "master.key"): SecretFileMode,
		o.ReleasesDir:                           ReleasesDirMode,
	}
	for p, want := range modes {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Errorf("%s: mode %04o, want %04o", p, got, want)
		}
	}
	key1, err := os.ReadFile(filepath.Join(dir, "etc", "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := crypto.ParseKEK(string(key1)); err != nil {
		t.Fatalf("master key: %v", err)
	}
	// The generated configuration loads with the panel's loader.
	cfg, err := config.Load(o.ConfigPath, func(k string) string {
		if k == "ZENITDECK_DATABASE_URL" {
			return o.DatabaseURL
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := crypto.LoadKEK(cfg.Secrets.MasterKey, cfg.Secrets.MasterKeyFile); err != nil {
		t.Fatalf("configured master key: %v", err)
	}

	// Second run: idempotent, nothing is overwritten.
	o.PublicURL = "https://other.example.org"
	steps, err = Init(o)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		if s.Created {
			t.Errorf("second run created %s", s.Path)
		}
	}
	key2, _ := os.ReadFile(filepath.Join(dir, "etc", "master.key"))
	if string(key1) != string(key2) {
		t.Fatal("master key was replaced")
	}
	if b, _ := os.ReadFile(o.ConfigPath); strings.Contains(string(b), "other.example.org") {
		t.Fatal("configuration was replaced")
	}

	// An existing master key with unsafe permissions is reported.
	if err := os.Chmod(filepath.Join(dir, "etc", "master.key"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(o); err == nil || (!strings.Contains(err.Error(), "all users") && !strings.Contains(err.Error(), "unsafe permissions")) {
		t.Fatalf("err = %v, want unsafe mode error", err)
	}
}

func TestInitValidatesBeforeWriting(t *testing.T) {
	dir := t.TempDir()
	_, err := Init(InitOptions{ConfigPath: filepath.Join(dir, "etc", "panel.json"), PublicURL: "http://insecure", ConfigOwner: NoOwner, ReleasesOwner: NoOwner})
	if err == nil {
		t.Fatal("expected an error")
	}
	if _, err := os.Stat(filepath.Join(dir, "etc")); !os.IsNotExist(err) {
		t.Fatalf("directory created despite invalid options: %v", err)
	}
}

func TestSecretModeProblem(t *testing.T) {
	tests := []struct {
		mode os.FileMode
		ok   bool
	}{
		{0o600, true}, {0o640, true}, {0o400, true}, {0o440, true},
		{0o644, false}, {0o660, false}, {0o602, false}, {0o666, false}, {0o604, false},
		{0o600 | os.ModeSymlink, false}, {0o600 | os.ModeDir, false}, {0o600 | os.ModeSetgid, false},
	}
	for _, tt := range tests {
		if got := SecretModeProblem(tt.mode) == ""; got != tt.ok {
			t.Errorf("mode %04o: ok = %v, want %v", tt.mode, got, tt.ok)
		}
	}
}

func TestRenderConfigScrubsCredentials(t *testing.T) {
	for _, raw := range []string{
		"https://admin:supersecret@deck.example.org",
		"postgres://owner:dbsecret@db.internal:5432/zenitdeck",
	} {
		_, err := RenderConfig(InitOptions{PublicURL: raw})
		if err == nil {
			t.Fatalf("expected error for %q", raw)
		}
		if strings.Contains(err.Error(), "supersecret") || strings.Contains(err.Error(), "dbsecret") {
			t.Fatalf("RenderConfig leaked credentials in error: %v", err)
		}
	}
}

func TestInitSecurityEdges(t *testing.T) {
	t.Run("no temp files left behind", func(t *testing.T) {
		dir := t.TempDir()
		etc := filepath.Join(dir, "etc")
		o := InitOptions{
			ConfigPath:    filepath.Join(etc, "panel.json"),
			ReleasesDir:   filepath.Join(dir, "releases"),
			PublicURL:     "https://deck.example.org",
			DatabaseURL:   "postgres://app@127.0.0.1/zenitdeck",
			ConfigOwner:   NoOwner,
			ReleasesOwner: NoOwner,
		}
		if _, err := Init(o); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(etc)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tmp-") {
				t.Fatalf("leftover temp file %s", e.Name())
			}
		}
	})

	t.Run("duplicate target paths refused", func(t *testing.T) {
		dir := t.TempDir()
		shared := filepath.Join(dir, "shared.env")
		o := InitOptions{
			ConfigPath:           filepath.Join(dir, "panel.json"),
			EnvPath:              shared,
			MigrationEnvPath:     shared,
			ReleasesDir:          filepath.Join(dir, "releases"),
			PublicURL:            "https://deck.example.org",
			DatabaseURL:          "postgres://app@127.0.0.1/zenitdeck",
			MigrationDatabaseURL: "postgres://owner@127.0.0.1/zenitdeck",
			ConfigOwner:          NoOwner,
			ReleasesOwner:        NoOwner,
		}
		if _, err := Init(o); err == nil || !strings.Contains(err.Error(), "same path") {
			t.Fatalf("err = %v, want duplicate path error", err)
		}
	})

	t.Run("symlinks refused for config dir, releases dir, and files", func(t *testing.T) {
		dir := t.TempDir()
		realDir := filepath.Join(dir, "real")
		_ = os.Mkdir(realDir, 0o750)
		linkDir := filepath.Join(dir, "etc-link")
		_ = os.Symlink(realDir, linkDir)
		o := InitOptions{
			ConfigPath:    filepath.Join(linkDir, "panel.json"),
			ReleasesDir:   filepath.Join(dir, "releases"),
			PublicURL:     "https://deck.example.org",
			ConfigOwner:   NoOwner,
			ReleasesOwner: NoOwner,
		}
		if _, err := Init(o); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("symlink config dir err = %v", err)
		}

		etc := filepath.Join(dir, "etc")
		_ = os.Mkdir(etc, 0o750)
		target := filepath.Join(dir, "secret-target")
		_ = os.WriteFile(target, []byte("keep"), 0o600)
		_ = os.Symlink(target, filepath.Join(etc, "master.key"))
		o.ConfigPath = filepath.Join(etc, "panel.json")
		if _, err := Init(o); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("symlink master.key err = %v", err)
		}

		// Dangling symlink must also be refused, not treated as ErrExists.
		etc2 := filepath.Join(dir, "etc2")
		_ = os.Mkdir(etc2, 0o750)
		_ = os.Symlink(filepath.Join(dir, "does-not-exist"), filepath.Join(etc2, "panel.env"))
		o2 := InitOptions{
			ConfigPath:    filepath.Join(etc2, "panel.json"),
			ReleasesDir:   filepath.Join(dir, "releases2"),
			PublicURL:     "https://deck.example.org",
			ConfigOwner:   NoOwner,
			ReleasesOwner: NoOwner,
		}
		if _, err := Init(o2); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("dangling symlink panel.env err = %v", err)
		}

		// Symlink releases dir refused.
		etc3 := filepath.Join(dir, "etc3")
		relLink := filepath.Join(dir, "rel-link")
		_ = os.Symlink(realDir, relLink)
		o3 := InitOptions{
			ConfigPath:    filepath.Join(etc3, "panel.json"),
			ReleasesDir:   relLink,
			PublicURL:     "https://deck.example.org",
			ConfigOwner:   NoOwner,
			ReleasesOwner: NoOwner,
		}
		if _, err := Init(o3); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("symlink releases dir err = %v", err)
		}
	})

	t.Run("unsafe existing env and migration env modes rejected", func(t *testing.T) {
		dir := t.TempDir()
		o := InitOptions{
			ConfigPath:           filepath.Join(dir, "etc", "panel.json"),
			ReleasesDir:          filepath.Join(dir, "releases"),
			PublicURL:            "https://deck.example.org",
			DatabaseURL:          "postgres://app@127.0.0.1/zenitdeck",
			MigrationDatabaseURL: "postgres://owner@127.0.0.1/zenitdeck",
			ConfigOwner:          NoOwner,
			ReleasesOwner:        NoOwner,
		}
		if _, err := Init(o); err != nil {
			t.Fatal(err)
		}
		envPath := filepath.Join(dir, "etc", "panel.env")
		_ = os.Chmod(envPath, 0o644)
		if _, err := Init(o); err == nil || !strings.Contains(err.Error(), "environment file") {
			t.Fatalf("unsafe panel.env err = %v", err)
		}
		_ = os.Chmod(envPath, SecretFileMode)
		migPath := filepath.Join(dir, "etc", "migrate.env")
		_ = os.Chmod(migPath, 0o640)
		if _, err := Init(o); err == nil || !strings.Contains(err.Error(), "migration env") {
			t.Fatalf("unsafe migrate.env err = %v", err)
		}
	})
}

func TestInitMigrationEnv(t *testing.T) {
	dir := t.TempDir()
	o := InitOptions{
		ConfigPath:           filepath.Join(dir, "etc", "panel.json"),
		ReleasesDir:          filepath.Join(dir, "lib", "releases"),
		PublicURL:            "https://deck.example.org",
		DatabaseURL:          "postgres://zenitdeck_app:app@127.0.0.1/zenitdeck",
		MigrationDatabaseURL: "postgres://zenitdeck:owner@127.0.0.1/zenitdeck",
		ConfigOwner:          NoOwner,
		ReleasesOwner:        NoOwner,
	}
	if _, err := Init(o); err != nil {
		t.Fatal(err)
	}
	mig := filepath.Join(dir, "etc", "migrate.env")
	fi, err := os.Stat(mig)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != MigrationEnvFileMode {
		t.Fatalf("migrate.env mode %04o", got)
	}
	b, _ := os.ReadFile(mig)
	if !strings.Contains(string(b), "\nZENITDECK_MIGRATION_DATABASE_URL="+o.MigrationDatabaseURL+"\n") {
		t.Fatalf("migrate.env:\n%s", b)
	}
	// The owner's URL never ends up in the panel's environment file.
	env, _ := os.ReadFile(filepath.Join(dir, "etc", "panel.env"))
	if strings.Contains(string(env), "owner@") || !strings.Contains(string(env), o.DatabaseURL) {
		t.Fatalf("panel.env:\n%s", env)
	}
	// Kept on the second run.
	o.MigrationDatabaseURL = "postgres://zenitdeck:changed@127.0.0.1/zenitdeck"
	steps, err := Init(o)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		if s.Path == mig && s.Created {
			t.Fatal("migrate.env replaced")
		}
	}
	// Without a migration URL no file is written.
	dir2 := t.TempDir()
	o2 := o
	o2.ConfigPath, o2.ReleasesDir, o2.MigrationDatabaseURL, o2.MigrationEnvPath = filepath.Join(dir2, "panel.json"), filepath.Join(dir2, "rel"), "", ""
	if _, err := Init(o2); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir2, "migrate.env")); !os.IsNotExist(err) {
		t.Fatalf("migrate.env without migration url: %v", err)
	}
	if _, err := RenderMigrationEnv("postgres://db\nZENITDECK_MASTER_KEY=x", time.Now()); err == nil {
		t.Fatal("newline accepted")
	}
}
