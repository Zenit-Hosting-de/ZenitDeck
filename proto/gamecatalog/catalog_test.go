package gamecatalog

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "update golden files")

func builtin(t *testing.T) *Catalog {
	t.Helper()
	c, err := Builtin()
	if err != nil {
		t.Fatalf("Builtin: %v", err)
	}
	return c
}

func TestBuiltinTemplates(t *testing.T) {
	c := builtin(t)
	var ids []string
	for _, tpl := range c.List() {
		ids = append(ids, tpl.ID)
	}
	want := "minecraft-java,palworld,rust,valheim"
	if got := strings.Join(ids, ","); got != want {
		t.Fatalf("ids = %s, want %s", got, want)
	}
}

const minimal = `{"id":"x","name":"X","revision":1,"installer":"steamcmd","steam":{"app_id":1},
"settings":[{"key":"port","label":"P","type":"port","default":"27015"}%s],
"ports":[{"name":"game","protocol":"udp","setting":"port"}],
"console":{"type":"none"},
"start":{"command":"%s","args":[%s]},
"config_files":[%s]}`

func doc(extraSettings, command, args, files string) string {
	return fmt.Sprintf(minimal, extraSettings, command, args, files)
}

func TestParseValidation(t *testing.T) {
	tests := []struct {
		name    string
		doc     string
		wantErr string
	}{
		{"ok", doc("", "{{install_dir}}/srv", `"-port","{{port}}"`, ""), ""},
		{"unknown field", strings.Replace(doc("", "{{install_dir}}/srv", "", ""), `"revision":1`, `"revision":1,"shell":"sh"`, 1), "unknown field"},
		{"relative command", doc("", "srv", "", ""), "start.command"},
		{"placeholder command other", doc("", "{{port}}/x", "", ""), "start.command"},
		{"dotdot command", doc("", "{{install_dir}}/../bin/sh", "", ""), `must not contain ".."`},
		{"unknown placeholder", doc("", "{{install_dir}}/srv", `"{{nope}}"`, ""), "unknown placeholder"},
		{"unknown filter", doc("", "{{install_dir}}/srv", `"{{port|exec}}"`, ""), "unknown filter"},
		{"unbalanced", doc("", "{{install_dir}}/srv", `"{{port"`, ""), "unbalanced"},
		{"abs config path", doc("", "{{install_dir}}/srv", "", `{"path":"/etc/passwd","format":"text","content":"x"}`), "invalid relative path"},
		{"dotdot config path", doc("", "{{install_dir}}/srv", "", `{"path":"a/../../etc/x","format":"text","content":"x"}`), "invalid relative path"},
		{"bad format", doc("", "{{install_dir}}/srv", "", `{"path":"a.cfg","format":"yaml","content":"x"}`), "format must be"},
		{"reserved key", doc(`,{"key":"install_dir","label":"x","type":"string"}`, "{{install_dir}}/srv", "", ""), "reserved key"},
		{"unanchored pattern", doc(`,{"key":"n","label":"x","type":"string","pattern":"[a-z]+"}`, "{{install_dir}}/srv", "", ""), "anchored"},
		{"bad default", doc(`,{"key":"n","label":"x","type":"int","min":1,"max":5,"default":"9"}`, "{{install_dir}}/srv", "", ""), "default"},
		{"secret default", doc(`,{"key":"pw","label":"x","type":"secret","default":"abc"}`, "{{install_dir}}/srv", "", ""), "secrets have no default"},
		{"privileged port", strings.Replace(doc("", "{{install_dir}}/srv", "", ""), `"default":"27015"}`, `"default":"27015","min":22}`, 1), "1024-65535"},
		{"enum option chars", doc(`,{"key":"e","label":"x","type":"enum","options":["a b"]}`, "{{install_dir}}/srv", "", ""), "invalid option"},
		{"rcon without password", strings.Replace(doc("", "{{install_dir}}/srv", "", ""), `"console":{"type":"none"}`, `"console":{"type":"rcon","port_setting":"port"}`, 1), "password_setting"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.doc))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Parse: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Parse error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x.json"), []byte(doc("", "{{install_dir}}/srv", "", "")), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := c.Get("x"); !ok {
		t.Fatal("extra template not loaded")
	}
	// Duplicate of a built-in id.
	b, _ := builtinFS.ReadFile("templates/rust.json")
	if err := os.WriteFile(filepath.Join(dir, "rust.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("Load duplicate = %v", err)
	}
	if _, err := Load("relative"); err == nil {
		t.Fatal("relative dir accepted")
	}
}

func TestIdentifiers(t *testing.T) {
	tests := []struct {
		fn   func(string) error
		in   string
		okay bool
	}{
		{ValidateInstanceID, "mc1", true},
		{ValidateInstanceID, "a", true},
		{ValidateInstanceID, "abcdefghijklmnopqrstuvwxyz", true},
		{ValidateInstanceID, "abcdefghijklmnopqrstuvwxyz1", false},
		{ValidateInstanceID, "1mc", false},
		{ValidateInstanceID, "mc-", false},
		{ValidateInstanceID, "m--c", false},
		{ValidateInstanceID, "MC", false},
		{ValidateInstanceID, "../x", false},
		{ValidateInstanceID, "", false},
		{ValidateVersion, "", true},
		{ValidateVersion, "1.21.4", true},
		{ValidateVersion, "staging", true},
		{ValidateVersion, "-beta", false},
		{ValidateVersion, "a b", false},
		{ValidateVersion, "+quit", false},
		{ValidateTemplateID, "rust", true},
		{ValidateTemplateID, "Rust", false},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			if err := tt.fn(tt.in); (err == nil) != tt.okay {
				t.Fatalf("validate(%q) = %v, want ok=%v", tt.in, err, tt.okay)
			}
		})
	}
}

func TestConsoleCommand(t *testing.T) {
	tests := []struct {
		in   string
		okay bool
	}{
		{"say hello", true},
		{"list", true},
		{"", false},
		{"   ", false},
		{"say a\nstop", false},
		{"say a\rstop", false},
		{"say \x1b[2J", false},
		{strings.Repeat("a", 513), false},
		{strings.Repeat("a", 512), true},
	}
	for _, tt := range tests {
		if err := ValidateConsoleCommand(tt.in, 512); (err == nil) != tt.okay {
			t.Errorf("ValidateConsoleCommand(%q) = %v, want ok=%v", tt.in, err, tt.okay)
		}
	}
}

func TestCheckDownloadURL(t *testing.T) {
	allowed := []string{"piston-data.mojang.com"}
	tests := []struct {
		in   string
		okay bool
	}{
		{"https://piston-data.mojang.com/v1/objects/abc/server.jar", true},
		{"https://piston-data.mojang.com:443/x", true},
		{"http://piston-data.mojang.com/x", false},
		{"https://evil.example/x", false},
		{"https://piston-data.mojang.com.evil.example/x", false},
		{"https://user@piston-data.mojang.com/x", false},
		{"https://piston-data.mojang.com:8443/x", false},
		{"file:///etc/passwd", false},
	}
	for _, tt := range tests {
		if err := CheckDownloadURL(tt.in, allowed); (err == nil) != tt.okay {
			t.Errorf("CheckDownloadURL(%q) = %v, want ok=%v", tt.in, err, tt.okay)
		}
	}
}

// TestSettingsInjection feeds hostile values into every string-like setting
// of every built-in template.
func TestSettingsInjection(t *testing.T) {
	attacks := []string{
		"a\nenable-rcon=false",
		"a\r\nx=y",
		`a" ,AdminPassword="x`,
		"a'b",
		"$(reboot)",
		"`id`",
		"a;rm -rf /",
		"%h",
		"${HOME}",
		"{{rcon_password}}",
		`a\`,
		"a)",
		"x=y",
		"a|b",
		" lead",
		"trail ",
		"a\x00b",
		"a b",
		strings.Repeat("x", 300),
	}
	c := builtin(t)
	for _, tpl := range c.List() {
		for _, s := range tpl.Settings {
			if s.Type != TypeString && s.Type != TypeSecret {
				continue
			}
			for _, a := range attacks {
				t.Run(tpl.ID+"/"+s.Key+"/"+fmt.Sprintf("%q", a), func(t *testing.T) {
					err := tpl.ValidateValues(map[string]string{s.Key: a})
					if err == nil || !errors.Is(err, ErrInvalid) {
						t.Fatalf("value %q accepted for %s", a, s.Key)
					}
				})
			}
		}
	}
}

func TestValueTypes(t *testing.T) {
	c := builtin(t)
	mc, _ := c.Get("minecraft-java")
	tests := []struct {
		key, val string
		okay     bool
	}{
		{"max_players", "20", true},
		{"max_players", "0", false},
		{"max_players", "501", false},
		{"max_players", "020", false},
		{"max_players", "+5", false},
		{"max_players", "1e3", false},
		{"port", "25565", true},
		{"port", "22", false},
		{"port", "70000", false},
		{"online_mode", "true", true},
		{"online_mode", "yes", false},
		{"difficulty", "hard", true},
		{"difficulty", "nightmare", false},
		{"eula", "true", true},
		{"eula", "false", false},
		{"level_name", "my_world", true},
		{"level_name", "my world", false},
		{"motd", "Hallo Welt! #1 ÄÖÜ", true},
		{"rcon_password", "short", false},
		{"rcon_password", "abcdefghijkl", true},
		{"unknown", "x", false},
	}
	for _, tt := range tests {
		t.Run(tt.key+"="+tt.val, func(t *testing.T) {
			if err := mc.ValidateValues(map[string]string{tt.key: tt.val}); (err == nil) != tt.okay {
				t.Fatalf("ValidateValues = %v, want ok=%v", err, tt.okay)
			}
		})
	}
}

func TestResolve(t *testing.T) {
	c := builtin(t)
	mc, _ := c.Get("minecraft-java")
	tests := []struct {
		name    string
		current map[string]string
		set     map[string]string
		unset   []string
		check   func(t *testing.T, got map[string]string)
		wantErr string
	}{
		{name: "eula required", set: map[string]string{}, wantErr: "eula: required"},
		{name: "defaults and generated secret", set: map[string]string{"eula": "true"}, check: func(t *testing.T, got map[string]string) {
			if got["port"] != "25565" || got["motd"] == "" || len(got["rcon_password"]) != 24 {
				t.Fatalf("got %v", got)
			}
		}},
		{name: "port clash", set: map[string]string{"eula": "true", "rcon_port": "25565"}, wantErr: "both use"},
		{name: "immutable after install", current: map[string]string{"eula": "true", "level_name": "world", "rcon_password": "abcdefghijklmn"},
			set: map[string]string{"level_name": "other"}, wantErr: "cannot be changed"},
		{name: "immutable same value ok", current: map[string]string{"eula": "true", "level_name": "world", "rcon_password": "abcdefghijklmn"},
			set: map[string]string{"level_name": "world", "motd": "new"}, check: func(t *testing.T, got map[string]string) {
				if got["motd"] != "new" || got["rcon_password"] != "abcdefghijklmn" {
					t.Fatalf("got %v", got)
				}
			}},
		{name: "empty secret keeps", current: map[string]string{"eula": "true", "rcon_password": "abcdefghijklmn"},
			set: map[string]string{"rcon_password": ""}, check: func(t *testing.T, got map[string]string) {
				if got["rcon_password"] != "abcdefghijklmn" {
					t.Fatalf("secret not kept: %v", got)
				}
			}},
		{name: "unset resets", current: map[string]string{"eula": "true", "motd": "x", "rcon_password": "abcdefghijklmn"},
			unset: []string{"motd"}, check: func(t *testing.T, got map[string]string) {
				if got["motd"] != "A ZenitDeck Minecraft server" {
					t.Fatalf("got %v", got)
				}
			}},
		{name: "unset unknown", current: map[string]string{"eula": "true"}, unset: []string{"x"}, wantErr: "unknown setting"},
		{name: "set and unset", current: map[string]string{"eula": "true"}, set: map[string]string{"motd": "a"}, unset: []string{"motd"}, wantErr: "both"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := mc.Resolve(tt.current, tt.set, tt.unset)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Resolve error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			tt.check(t, got)
		})
	}
}

func TestPublicSettings(t *testing.T) {
	c := builtin(t)
	pw, _ := c.Get("palworld")
	vals, err := pw.Resolve(nil, map[string]string{"server_password": "geheim123"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pub, keys := pw.PublicSettings(vals)
	if _, ok := pub["admin_password"]; ok {
		t.Fatal("secret in public settings")
	}
	if strings.Join(keys, ",") != "admin_password,server_password" {
		t.Fatalf("secret keys = %v", keys)
	}
}

func fixedValues(t *testing.T, tpl *Template) map[string]string {
	t.Helper()
	set := map[string]string{}
	for _, s := range tpl.Settings {
		switch {
		case s.Type == TypeSecret:
			set[s.Key] = "Secret" + strings.Repeat("x", max(s.MinLength, 6))
		case s.Key == "eula":
			set[s.Key] = "true"
		}
	}
	v, err := tpl.Resolve(nil, set, nil)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	return v
}

var goldenBuiltins = Builtins{
	InstanceID: "demo", InstanceDir: "/srv/zenitdeck/gameservers/demo", InstallDir: "/srv/zenitdeck/gameservers/demo/server",
	DataDir: "/srv/zenitdeck/gameservers/demo/data", HomeDir: "/srv/zenitdeck/gameservers/demo/home", Java: "/usr/bin/java",
}

// TestRenderGolden renders every built-in template with fixed values.
func TestRenderGolden(t *testing.T) {
	c := builtin(t)
	for _, tpl := range c.List() {
		t.Run(tpl.ID, func(t *testing.T) {
			r, err := tpl.Render(fixedValues(t, tpl), goldenBuiltins)
			if err != nil {
				t.Fatalf("Render: %v", err)
			}
			var b strings.Builder
			fmt.Fprintf(&b, "command: %s\n", r.Command)
			for _, a := range r.Args {
				fmt.Fprintf(&b, "arg: %q\n", a)
			}
			for _, e := range r.Env {
				fmt.Fprintf(&b, "env: %s=%q\n", e.Name, e.Value)
			}
			for _, p := range r.Ports {
				fmt.Fprintf(&b, "port: %s %s/%d\n", p.Name, p.Protocol, p.Port)
			}
			files := append([]RenderedFile(nil), r.Files...)
			sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
			for _, f := range files {
				fmt.Fprintf(&b, "--- file %s\n%s", f.Path, f.Content)
			}
			golden(t, filepath.Join("testdata", tpl.ID+".golden"), b.String())
		})
	}
}

func TestRenderRejects(t *testing.T) {
	c := builtin(t)
	mc, _ := c.Get("minecraft-java")
	vals := fixedValues(t, mc)
	t.Run("no java", func(t *testing.T) {
		b := goldenBuiltins
		b.Java = ""
		if _, err := mc.Render(vals, b); err == nil {
			t.Fatal("rendered without java")
		}
	})
	t.Run("hostile builtin", func(t *testing.T) {
		b := goldenBuiltins
		b.InstallDir = "/srv/x;rm"
		if _, err := mc.Render(vals, b); err == nil {
			t.Fatal("hostile builtin accepted")
		}
	})
	t.Run("hostile stored value", func(t *testing.T) {
		v := map[string]string{}
		for k, x := range vals {
			v[k] = x
		}
		v["motd"] = "x\nenable-rcon=false"
		if _, err := mc.Render(v, goldenBuiltins); err == nil {
			t.Fatal("hostile stored value rendered")
		}
	})
	t.Run("missing value", func(t *testing.T) {
		v := map[string]string{"eula": "true"}
		if _, err := mc.Render(v, goldenBuiltins); err == nil {
			t.Fatal("unresolved values rendered")
		}
	})
}

func TestFlagArgDropped(t *testing.T) {
	c := builtin(t)
	vh, _ := c.Get("valheim")
	vals := fixedValues(t, vh)
	vals["crossplay"] = "false"
	r, err := vh.Render(vals, goldenBuiltins)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range r.Args {
		if a == "" || a == "-crossplay" {
			t.Fatalf("unexpected arg %q in %v", a, r.Args)
		}
	}
	vals["crossplay"] = "true"
	r, _ = vh.Render(vals, goldenBuiltins)
	if r.Args[len(r.Args)-1] != "-crossplay" {
		t.Fatalf("crossplay flag missing: %v", r.Args)
	}
}

func TestGenerateSecret(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		s, err := GenerateSecret(24, 64)
		if err != nil || len(s) != 24 || strings.Trim(s, secretAlphabet) != "" || seen[s] {
			t.Fatalf("GenerateSecret = %q, %v", s, err)
		}
		seen[s] = true
	}
	if s, _ := GenerateSecret(30, 12); len(s) != 12 {
		t.Fatalf("max length not applied: %q", s)
	}
}

func golden(t *testing.T, file, got string) {
	t.Helper()
	if *update {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read golden (run with -update): %v", err)
	}
	if string(want) != got {
		t.Fatalf("%s mismatch (run with -update)\n--- got\n%s\n--- want\n%s", file, got, want)
	}
}
