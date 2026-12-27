package gamecatalog

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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

func TestPortOffsetCollisions(t *testing.T) {
	t.Run("resolve offset collides with console port across protocols", func(t *testing.T) {
		raw := `{"id":"off","name":"Off","revision":1,"installer":"steamcmd","steam":{"app_id":1},
"settings":[
  {"key":"port","label":"Game","type":"port","default":"25574","max":65534},
  {"key":"rcon_port","label":"RCON","type":"port","default":"25575"},
  {"key":"rcon_pw","label":"PW","type":"secret","generate":true,"min_length":12,"max_length":64}
],
"ports":[
  {"name":"game","protocol":"udp","setting":"port"},
  {"name":"query","protocol":"udp","setting":"port","offset":1},
  {"name":"rcon","protocol":"tcp","setting":"rcon_port"}
],
"console":{"type":"rcon","port_setting":"rcon_port","password_setting":"rcon_pw"},
"start":{"command":"{{install_dir}}/srv","args":[]},
"config_files":[]}`
		tpl, err := Parse([]byte(raw))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if _, err := tpl.Resolve(nil, nil, nil); err == nil || !strings.Contains(err.Error(), "console port 25575 equals port query") {
			t.Fatalf("Resolve collision error = %v", err)
		}
		// Non-colliding offset ports are allowed.
		vals, err := tpl.Resolve(nil, map[string]string{"port": "25570", "rcon_port": "25575"}, nil)
		if err != nil {
			t.Fatalf("Resolve non-colliding: %v", err)
		}
		if _, err := tpl.ResolvePorts(vals); err != nil {
			t.Fatalf("ResolvePorts non-colliding: %v", err)
		}
		// Same protocol collision with an offset port.
		rawSame := strings.Replace(raw, `{"name":"rcon","protocol":"tcp","setting":"rcon_port"}`, `{"name":"rcon","protocol":"udp","setting":"rcon_port"}`, 1)
		tplSame, err := Parse([]byte(rawSame))
		if err != nil {
			t.Fatalf("Parse same proto: %v", err)
		}
		if _, err := tplSame.Resolve(nil, nil, nil); err == nil || !strings.Contains(err.Error(), "both use udp/25575") {
			t.Fatalf("Resolve same-proto offset collision error = %v", err)
		}
	})

	t.Run("offset collides with console port omitted from ports list", func(t *testing.T) {
		raw := `{"id":"off2","name":"Off2","revision":1,"installer":"steamcmd","steam":{"app_id":1},
"settings":[
  {"key":"port","label":"Game","type":"port","default":"2456","max":65534},
  {"key":"rcon_port","label":"RCON","type":"port","default":"2457"},
  {"key":"rcon_pw","label":"PW","type":"secret","generate":true,"min_length":12,"max_length":64}
],
"ports":[
  {"name":"game","protocol":"udp","setting":"port"},
  {"name":"query","protocol":"udp","setting":"port","offset":1}
],
"console":{"type":"rcon","port_setting":"rcon_port","password_setting":"rcon_pw"},
"start":{"command":"{{install_dir}}/srv","args":[]},
"config_files":[]}`
		tpl, err := Parse([]byte(raw))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if _, err := tpl.Resolve(nil, nil, nil); err == nil || !strings.Contains(err.Error(), "console port 2457 equals port query") {
			t.Fatalf("Resolve error = %v", err)
		}
		if _, err := tpl.ResolvePorts(map[string]string{"port": "2456"}); err == nil || !strings.Contains(err.Error(), "console port") {
			t.Fatalf("ResolvePorts missing console port error = %v", err)
		}
	})

	t.Run("parse rejects offset overflow and static collisions", func(t *testing.T) {
		tests := []struct {
			name    string
			doc     string
			wantErr string
		}{
			{
				name: "offset exceeds 65535",
				doc: `{"id":"x","name":"X","revision":1,"installer":"steamcmd","steam":{"app_id":1},
"settings":[{"key":"port","label":"P","type":"port","default":"2456"}],
"ports":[{"name":"game","protocol":"udp","setting":"port"},{"name":"query","protocol":"udp","setting":"port","offset":1}],
"console":{"type":"none"},"start":{"command":"{{install_dir}}/srv","args":[]},"config_files":[]}`,
				wantErr: "exceeds 65535",
			},
			{
				name: "duplicate protocol setting offset",
				doc: `{"id":"x","name":"X","revision":1,"installer":"steamcmd","steam":{"app_id":1},
"settings":[{"key":"port","label":"P","type":"port","default":"2456"}],
"ports":[{"name":"game","protocol":"udp","setting":"port"},{"name":"dup","protocol":"udp","setting":"port"}],
"console":{"type":"none"},"start":{"command":"{{install_dir}}/srv","args":[]},"config_files":[]}`,
				wantErr: "collides with ports[0]",
			},
			{
				name: "fixed ports collide via offset",
				doc: `{"id":"x","name":"X","revision":1,"installer":"steamcmd","steam":{"app_id":1},
"settings":[
  {"key":"p1","label":"P1","type":"port","min":2455,"max":2455,"default":"2455"},
  {"key":"p2","label":"P2","type":"port","min":2456,"max":2456,"default":"2456"}
],
"ports":[
  {"name":"a","protocol":"udp","setting":"p1","offset":1},
  {"name":"b","protocol":"udp","setting":"p2"}
],
"console":{"type":"none"},"start":{"command":"{{install_dir}}/srv","args":[]},"config_files":[]}`,
				wantErr: "fixed port collides",
			},
			{
				name: "fixed console port collides via offset",
				doc: `{"id":"x","name":"X","revision":1,"installer":"steamcmd","steam":{"app_id":1},
"settings":[
  {"key":"p1","label":"P1","type":"port","min":2455,"max":2455,"default":"2455"},
  {"key":"rcon","label":"R","type":"port","min":2456,"max":2456,"default":"2456"},
  {"key":"pw","label":"PW","type":"secret","generate":true,"min_length":12,"max_length":64}
],
"ports":[
  {"name":"query","protocol":"udp","setting":"p1","offset":1},
  {"name":"rcon","protocol":"tcp","setting":"rcon"}
],
"console":{"type":"rcon","port_setting":"rcon","password_setting":"pw"},
"start":{"command":"{{install_dir}}/srv","args":[]},"config_files":[]}`,
				wantErr: "collides with console port",
			},
			{
				name: "same port different protocol allowed",
				doc: `{"id":"x","name":"X","revision":1,"installer":"steamcmd","steam":{"app_id":1},
"settings":[{"key":"port","label":"P","type":"port","default":"2456"}],
"ports":[
  {"name":"game","protocol":"udp","setting":"port"},
  {"name":"tcp","protocol":"tcp","setting":"port"}
],
"console":{"type":"none"},"start":{"command":"{{install_dir}}/srv","args":[]},"config_files":[]}`,
				wantErr: "",
			},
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
	})

	t.Run("resolve ports rejects non-canonical, overflow, and bad offset", func(t *testing.T) {
		tpl := &Template{
			Ports: []Port{{Name: "game", Protocol: "udp", Setting: "port", Offset: 1}},
		}
		for _, val := range []string{"", "02456", "+2456", "0", "65535", "9223372036854775807", "abc"} {
			if _, err := tpl.ResolvePorts(map[string]string{"port": val}); err == nil {
				t.Errorf("ResolvePorts accepted port=%q", val)
			}
		}
		tplBadOff := &Template{
			Ports: []Port{{Name: "game", Protocol: "udp", Setting: "port", Offset: -1}},
		}
		if _, err := tplBadOff.ResolvePorts(map[string]string{"port": "2456"}); err == nil {
			t.Error("ResolvePorts accepted negative offset")
		}
	})
}

func TestGeneratedSecretValidation(t *testing.T) {
	t.Run("GenerateSecret bounds", func(t *testing.T) {
		s, err := GenerateSecret(0, 12)
		if err != nil || len(s) != 12 {
			t.Fatalf("GenerateSecret(0, 12) = %q, %v (want len 12)", s, err)
		}
		s, err = GenerateSecret(0, 0)
		if err != nil || len(s) != 24 {
			t.Fatalf("GenerateSecret(0, 0) = %q, %v (want len 24)", s, err)
		}
		if _, err := GenerateSecret(-1, 12); err == nil {
			t.Fatal("negative n accepted")
		}
		if _, err := GenerateSecret(12, -1); err == nil {
			t.Fatal("negative maxLen accepted")
		}
		if _, err := GenerateSecret(MaxStringLength+1, 0); err == nil {
			t.Fatal("oversized n accepted")
		}
	})

	t.Run("parse validation for generated secrets and patterns", func(t *testing.T) {
		tests := []struct {
			name    string
			setting string
			wantErr string
		}{
			{"short max_length", `{"key":"pw","label":"PW","type":"secret","generate":true,"max_length":8}`, "at least 12"},
			{"digits only pattern", `{"key":"pw","label":"PW","type":"secret","generate":true,"pattern":"^[0-9]+$"}`, "incompatible"},
			{"lowercase only pattern", `{"key":"pw","label":"PW","type":"secret","generate":true,"pattern":"^[a-z]+$"}`, "incompatible"},
			{"empty match pattern", `{"key":"pw","label":"PW","type":"secret","generate":true,"pattern":"^$"}`, "incompatible"},
			{"pattern max len mismatch", `{"key":"pw","label":"PW","type":"secret","generate":true,"max_length":64,"pattern":"^[A-Za-z0-9]{1,16}$"}`, "incompatible"},
			{"leading letter only", `{"key":"pw","label":"PW","type":"secret","generate":true,"pattern":"^[A-Za-z][A-Za-z0-9._-]+$"}`, "incompatible"},
			{"valid bounded pattern", `{"key":"pw","label":"PW","type":"secret","generate":true,"min_length":12,"max_length":16,"pattern":"^[A-Za-z0-9]{12,16}$"}`, ""},
			{"alternation escapes anchors", `{"key":"s","label":"S","type":"string","pattern":"^a|b$"}`, "anchored"},
			{"escaped dollar", `{"key":"s","label":"S","type":"string","pattern":"^a\\$"}`, "anchored"},
			{"inline multiline flag", `{"key":"s","label":"S","type":"string","pattern":"^(?m)a$"}`, "anchored"},
			{"grouped alternation anchored", `{"key":"s","label":"S","type":"string","pattern":"^(?:a|b)$"}`, ""},
			{"duplicate enum option", `{"key":"e","label":"E","type":"enum","options":["a","a"]}`, "duplicate option"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				raw := doc(","+tt.setting, "{{install_dir}}/srv", "", "")
				tpl, err := Parse([]byte(raw))
				if tt.wantErr == "" {
					if err != nil {
						t.Fatalf("Parse: %v", err)
					}
					if strings.Contains(tt.setting, `"generate":true`) {
						vals, err := tpl.Resolve(nil, nil, nil)
						if err != nil {
							t.Fatalf("Resolve: %v", err)
						}
						s, _ := tpl.Setting("pw")
						if err := s.Check(vals["pw"]); err != nil {
							t.Fatalf("generated secret failed Check: %v", err)
						}
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Parse error = %v, want %q", err, tt.wantErr)
				}
			})
		}
	})

	t.Run("resolve rejects weak or incompatible unvalidated generated secret", func(t *testing.T) {
		tpl := &Template{
			Settings: []Setting{{Key: "pw", Type: TypeSecret, Generate: true, MaxLength: 4}},
		}
		if _, err := tpl.Resolve(nil, nil, nil); err == nil || !strings.Contains(err.Error(), "at least 12") {
			t.Fatalf("Resolve error = %v", err)
		}
		re := regexp.MustCompile(`^[0-9]+$`)
		tpl2 := &Template{
			Settings: []Setting{{Key: "pw", Type: TypeSecret, Generate: true, MinLength: 12, MaxLength: 64, Pattern: `^[0-9]+$`, re: re}},
		}
		if _, err := tpl2.Resolve(nil, nil, nil); err == nil || !strings.Contains(err.Error(), "does not match") {
			t.Fatalf("Resolve error = %v", err)
		}
	})

	t.Run("control and format characters rejected", func(t *testing.T) {
		s := &Setting{Key: "pw", Type: TypeSecret, MinLength: 0, MaxLength: 64}
		for _, bad := range []string{"a\x00b", "a\x1bb", "a\x7fb", "a\u0085b", "a\u202eb", "a\u200bb", "\ufeffabc", "a\u2028b", "a\xffb"} {
			if err := s.Check(bad); err == nil || !errors.Is(err, ErrInvalid) {
				t.Errorf("Check(%q) accepted", bad)
			}
		}
	})
}

func TestDuplicateKeysTrailingDataAndPlaceholders(t *testing.T) {
	base := doc("", "{{install_dir}}/srv", "", "")
	tests := []struct {
		name    string
		doc     string
		wantErr string
	}{
		{"duplicate setting key", doc(`,{"key":"port","label":"P2","type":"port"}`, "{{install_dir}}/srv", "", ""), "duplicate or reserved key"},
		{"duplicate JSON key", strings.Replace(base, `"revision":1`, `"revision":1,"revision":2`, 1), "duplicate JSON key"},
		{"duplicate JSON env key", strings.Replace(base, `"args":[]`, `"args":[],"env":{"A":"1","A":"2"}`, 1), "duplicate JSON key"},
		{"trailing JSON object", base + ` {}`, "trailing data"},
		{"trailing garbage", base + ` garbage`, "trailing data"},
		{"trailing whitespace ok", base + " \n\t ", ""},
		{"empty trailing filter", doc("", "{{install_dir}}/srv", `"{{port|}}"`, ""), "empty filter"},
		{"filter on non-bool setting", doc("", "{{install_dir}}/srv", `"{{port|ue_bool}}"`, ""), "requires a bool setting"},
		{"filter on builtin var", doc("", "{{install_dir}}/srv", `"{{install_dir|int01}}"`, ""), "requires a bool setting"},
		{"placeholder in start command suffix", doc("", "{{install_dir}}/{{port}}", "", ""), "must not contain placeholders"},
		{"empty start command suffix", doc("", "{{install_dir}}/", "", ""), "invalid executable path"},
		{"unclean start command suffix", doc("", "{{install_dir}}/./srv", "", ""), "invalid executable path"},
		{"double slash start command suffix", doc("", "{{install_dir}}//srv", "", ""), "invalid executable path"},
		{"newline in start command", doc("", "{{install_dir}}/srv\\nExecStartPre=/bin/sh", "", ""), "printable"},
		{"semicolon in start command", doc("", "{{install_dir}}/srv;id", "", ""), "invalid executable path"},
		{"space in start command", doc("", "{{install_dir}}/srv arg", "", ""), "invalid executable path"},
		{"unclean absolute command", doc("", "/usr/bin//java", "", ""), "clean absolute path"},
		{"placeholder in absolute command", doc("", "/usr/bin/{{port}}", "", ""), "must not contain placeholders"},
		{"config path file dir conflict", doc("", "{{install_dir}}/srv", "", `{"path":"a","format":"text","content":"x"},{"path":"a/b","format":"text","content":"y"}`), "conflicts with"},
		{"dot jar name", strings.Replace(base, `"installer":"steamcmd","steam":{"app_id":1}`, `"installer":"minecraft","minecraft":{"manifest_url":"https://piston-meta.mojang.com/m.json","allowed_hosts":["piston-meta.mojang.com"],"jar":".jar"}`, 1), "minecraft.jar"},
		{"double dot jar name", strings.Replace(base, `"installer":"steamcmd","steam":{"app_id":1}`, `"installer":"minecraft","minecraft":{"manifest_url":"https://piston-meta.mojang.com/m.json","allowed_hosts":["piston-meta.mojang.com"],"jar":"..jar"}`, 1), "minecraft.jar"},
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

func TestInvalidPathsAndLoadDirSecurity(t *testing.T) {
	badPaths := []string{
		"", ".", "..", "../a", "a/../b", "a/..", "/etc/passwd",
		"a//b", "a/", "./a", "a/./b", `a\b`, "a\x00b", "a\nb",
		"a\u202eb", strings.Repeat("a", 256),
	}
	for _, p := range badPaths {
		if err := ValidateRelPath(p); err == nil {
			t.Errorf("ValidateRelPath(%q) accepted", p)
		}
	}

	if err := CheckDownloadURL("https:///path", []string{""}); err == nil {
		t.Error("CheckDownloadURL accepted empty host")
	}
	if err := CheckDownloadURL(`https://piston-data.mojang.com\@evil.example/x`, []string{"piston-data.mojang.com"}); err == nil {
		t.Error("CheckDownloadURL accepted backslash")
	}
	if err := CheckDownloadURL("https://piston-data.mojang.com/x\u202e", []string{"piston-data.mojang.com"}); err == nil {
		t.Error("CheckDownloadURL accepted bidi control char")
	}

	// Render defense-in-depth on an unvalidated Template struct.
	badTpl := &Template{
		Start:       Start{Command: "{{install_dir}}/srv"},
		ConfigFiles: []ConfigFile{{Path: "../escape", Format: FormatText, Content: "x"}},
	}
	if _, err := badTpl.Render(map[string]string{}, goldenBuiltins); err == nil || !strings.Contains(err.Error(), "invalid relative path") {
		t.Fatalf("Render accepted traversal config path: %v", err)
	}
	badFilterTpl := &Template{
		Settings: []Setting{{Key: "name", Type: TypeString, MaxLength: 32}},
		Start:    Start{Command: "{{install_dir}}/srv", Args: []string{"{{name|}}"}},
	}
	if _, err := badFilterTpl.Render(map[string]string{"name": "ok"}, goldenBuiltins); err == nil || !strings.Contains(err.Error(), "empty filter") {
		t.Fatalf("Render accepted empty filter: %v", err)
	}

	// Non-existent absolute template_dir returns built-ins only.
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	c, err := Load(missing)
	if err != nil || len(c.List()) != 4 {
		t.Fatalf("Load(missing) = %v, len=%d", err, len(c.List()))
	}

	// Unclean absolute template_dir rejected.
	if _, err := Load(t.TempDir() + "/a/../b"); err == nil {
		t.Fatal("unclean template_dir accepted")
	}
	if _, err := Load(t.TempDir() + string(filepath.Separator)); err == nil {
		t.Fatal("trailing slash template_dir accepted")
	}

	// Directory with glob metacharacters works via os.ReadDir.
	globDir := filepath.Join(t.TempDir(), "[custom]")
	if err := os.MkdirAll(globDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globDir, "x.json"), []byte(doc("", "{{install_dir}}/srv", "", "")), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := Load(globDir); err != nil {
		t.Fatalf("Load(globDir): %v", err)
	} else if _, ok := c.Get("x"); !ok {
		t.Fatal("template in globDir not loaded")
	}

	// Symlink template rejected.
	symDir := t.TempDir()
	target := filepath.Join(t.TempDir(), "target.json")
	if err := os.WriteFile(target, []byte(doc("", "{{install_dir}}/srv", "", "")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(symDir, "sym.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(symDir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("Load symlink = %v", err)
	}
	targetInfo, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readRegularTemplate(filepath.Join(symDir, "sym.json"), targetInfo); err == nil {
		t.Fatal("readRegularTemplate followed symlink despite O_NOFOLLOW")
	}

	// Directory ending in .json rejected.
	subDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(subDir, "bad.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(subDir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("Load dir.json = %v", err)
	}

	// Oversized template file rejected.
	bigDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(bigDir, "big.json"), make([]byte, MaxTemplateBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(bigDir); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("Load oversized = %v", err)
	}
}
