package gameservers

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/proto/gamecatalog"
)

var update = flag.Bool("update", false, "update golden files")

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

func goldenValues(t *testing.T, tpl *gamecatalog.Template) map[string]string {
	t.Helper()
	set := map[string]string{}
	for _, s := range tpl.Settings {
		switch {
		case s.Type == gamecatalog.TypeSecret:
			set[s.Key] = "Secret" + strings.Repeat("x", max(s.MinLength, 6))
		case s.Key == "eula":
			set[s.Key] = "true"
		}
	}
	v, err := tpl.Resolve(nil, set, nil)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// TestUnitGolden renders the unit of every built-in template.
func TestUnitGolden(t *testing.T) {
	cat, err := gamecatalog.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{SteamCMDPath: "/usr/games/steamcmd", JavaPath: "/usr/bin/java"}.WithDefaults()
	s := &Service{cfg: cfg}
	for _, tpl := range cat.List() {
		t.Run(tpl.ID, func(t *testing.T) {
			r, err := tpl.Render(goldenValues(t, tpl), s.builtins("demo"))
			if err != nil {
				t.Fatal(err)
			}
			unit, err := RenderUnit(UnitSpec{InstanceID: "demo", TemplateID: tpl.ID, TemplateName: unitSafeName(tpl.Name),
				User: "zd-gs-demo", Dir: s.instanceDir("demo"), WorkDir: s.installDir("demo"), Command: r.Command, Args: r.Args,
				Env: r.Env, StopSignal: tpl.Start.StopSignal, StopTimeout: tpl.Start.StopTimeoutSeconds})
			if err != nil {
				t.Fatal(err)
			}
			golden(t, filepath.Join("testdata", "unit-"+tpl.ID+".golden"), unit)
		})
	}
}

func TestUnitStdinAndSocketGolden(t *testing.T) {
	spec := UnitSpec{InstanceID: "box", TemplateID: "custom", TemplateName: "Custom (stdin)", User: "zd-gs-box",
		Dir: "/srv/zenitdeck/gameservers/box", WorkDir: "/srv/zenitdeck/gameservers/box/server",
		Command: "/srv/zenitdeck/gameservers/box/server/run", Args: []string{"100%", "a$b", `q"x`, `back\slash`, ""},
		Env: []gamecatalog.EnvVar{{Name: "A", Value: "1 2"}}, ConsoleFIFO: "/run/zenitdeck/gameservers/box.fifo"}
	unit, err := RenderUnit(spec)
	if err != nil {
		t.Fatal(err)
	}
	sock, err := RenderSocket("box", spec.ConsoleFIFO)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, filepath.Join("testdata", "unit-stdin.golden"), unit+"--- socket\n"+sock)
}

func TestRenderUnitRejects(t *testing.T) {
	base := UnitSpec{InstanceID: "box", TemplateID: "custom", TemplateName: "Custom", User: "zd-gs-box",
		Dir: "/srv/gs/box", WorkDir: "/srv/gs/box/server", Command: "/srv/gs/box/server/run"}
	tests := []struct {
		name string
		mod  func(u *UnitSpec)
	}{
		{"newline arg", func(u *UnitSpec) { u.Args = []string{"a\nExecStartPre=/bin/sh"} }},
		{"user mismatch", func(u *UnitSpec) { u.User = "root" }},
		{"relative command", func(u *UnitSpec) { u.Command = "run" }},
		{"command with space", func(u *UnitSpec) { u.Command = "/srv/gs/box/server/run x" }},
		{"workdir outside", func(u *UnitSpec) { u.WorkDir = "/etc" }},
		{"bad env name", func(u *UnitSpec) { u.Env = []gamecatalog.EnvVar{{Name: "A=B", Value: "x"}} }},
		{"env newline", func(u *UnitSpec) { u.Env = []gamecatalog.EnvVar{{Name: "A", Value: "x\ny"}} }},
		{"description injection", func(u *UnitSpec) { u.TemplateName = "x\n[Service]" }},
		{"bad signal", func(u *UnitSpec) { u.StopSignal = "SIGKILL" }},
		{"bad instance", func(u *UnitSpec) { u.InstanceID = "../x" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u := base
			tt.mod(&u)
			if _, err := RenderUnit(u); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	if _, err := RenderUnit(base); err != nil {
		t.Fatalf("base spec: %v", err)
	}
}

func TestSystemdQuote(t *testing.T) {
	tests := []struct{ in, want string }{
		{"plain", `"plain"`},
		{"", `""`},
		{"a b", `"a b"`},
		{"50%", `"50%%"`},
		{"$HOME", `"$$HOME"`},
		{`a"b`, `"a\"b"`},
		{`a\b`, `"a\\b"`},
	}
	for _, tt := range tests {
		got, err := systemdQuote(tt.in)
		if err != nil || got != tt.want {
			t.Errorf("systemdQuote(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
		}
	}
	if _, err := systemdQuote("a\tb"); err == nil {
		t.Error("control character accepted")
	}
}

func TestRenderUnitEnvironmentFile(t *testing.T) {
	base := UnitSpec{InstanceID: "box", TemplateID: "custom", TemplateName: "Custom", User: "zd-gs-box",
		Dir: "/srv/gs/box", WorkDir: "/srv/gs/box/server", Command: "/srv/gs/box/server/run",
		Env:             []gamecatalog.EnvVar{{Name: "PUBLIC", Value: "1"}},
		EnvironmentFile: "/var/lib/zenitdeck/gameservers/box.env"}
	unit, err := RenderUnit(base)
	if err != nil {
		t.Fatalf("RenderUnit: %v", err)
	}
	if !strings.Contains(unit, "Environment=\"PUBLIC=1\"\nEnvironmentFile=/var/lib/zenitdeck/gameservers/box.env\n") {
		t.Fatalf("unexpected unit:\n%s", unit)
	}
	for _, bad := range []string{"relative.env", "/tmp/bad path.env", "/tmp/a\nExecStart=/bin/sh"} {
		u := base
		u.EnvironmentFile = bad
		if _, err := RenderUnit(u); err == nil {
			t.Errorf("accepted bad EnvironmentFile %q", bad)
		}
	}
}

func TestRenderEnvFile(t *testing.T) {
	got, err := RenderEnvFile([]gamecatalog.EnvVar{
		{Name: "A", Value: "plain"},
		{Name: "B", Value: `100% $HOME "q" \slash`},
	})
	if err != nil {
		t.Fatalf("RenderEnvFile: %v", err)
	}
	want := "A=\"plain\"\nB=\"100% $HOME \\\"q\\\" \\\\slash\"\n"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	for _, bad := range []gamecatalog.EnvVar{
		{Name: "BAD=NAME", Value: "x"},
		{Name: "NL", Value: "a\nb"},
		{Name: "TAB", Value: "a\tb"},
	} {
		if _, err := RenderEnvFile([]gamecatalog.EnvVar{bad}); err == nil {
			t.Errorf("accepted bad env %+v", bad)
		}
	}
}
