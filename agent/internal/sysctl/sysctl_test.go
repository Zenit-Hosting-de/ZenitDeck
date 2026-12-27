package sysctl

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeProc creates a root with /proc/sys parameter files.
func fakeProc(t *testing.T, params map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, v := range params {
		full := filepath.Join(root, "proc/sys", p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

var fixtureParams = map[string]string{
	"net/ipv4/ip_forward":              "0\n",
	"net/ipv4/ip_local_port_range":     "32768\t60999\n",
	"net/ipv4/conf/eth0.100/rp_filter": "1\n",
	"vm/swappiness":                    "60\n",
	"kernel/core_pattern":              "core\n",
	"kernel/modprobe":                  "/sbin/modprobe\n",
	"kernel/usermodehelper/bset":       "4294967295\t31\n",
	"fs/binfmt_misc/register":          "",
	"net/core/somaxconn":               "4096\n",
	"net/ipv6/conf/all/disable_ipv6":   "0\n",
	"net/netfilter/nf_conntrack_max":   "262144\n",
	"kernel/sched_autogroup_enabled":   "1\n",
	"net/ipv4/tcp_congestion_control":  "cubic\n",
}

func newTest(t *testing.T) (*Sysctl, string) {
	t.Helper()
	root := fakeProc(t, fixtureParams)
	s, err := New(root, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	return s, root
}

func TestCanonical(t *testing.T) {
	tests := []struct {
		in, want string
		ok       bool
	}{
		{"net.ipv4.ip_forward", "net.ipv4.ip_forward", true},
		{"net/ipv4/ip_forward", "net.ipv4.ip_forward", true},
		{"net.ipv4.conf.eth0/100.rp_filter", "net.ipv4.conf.eth0/100.rp_filter", true},
		{"net/ipv4/conf/eth0.100/rp_filter", "net.ipv4.conf.eth0/100.rp_filter", true},
		{"vm.swappiness", "vm.swappiness", true},
		{"", "", false},
		{"Net.ipv4", "", false},
		{"net..ipv4", "", false},
		{".net", "", false},
		{"net.", "", false},
		{"net/../../etc/passwd", "", false},
		{"net.ipv4.conf.//.x", "", false},
		{"net ipv4", "", false},
		{"net.ipv4;rm", "", false},
		{"net.ipv4.ip_forward\n", "", false},
		{"net.ipv4.ip_forward\r", "", false},
		{"net.ipv4\x00.ip_forward", "", false},
		{"net.ipv4\t.ip_forward", "", false},
		{"net.ipv4\x1b.ip_forward", "", false},
		{"net.ipv4\x7f.ip_forward", "", false},
		{`net\ipv4\ip_forward`, "", false},
		{"net.ipv4.conf./.rp_filter", "", false},
		{"net.ipv4.conf.//.rp_filter", "", false},
		{"/net/ipv4/ip_forward", "", false},
		{"net/ipv4/", "", false},
		{"net/./ip_forward", "", false},
		{strings.Repeat("a", MaxKeyLen+1), "", false},
		{"-", "", false},
		{"-net.ipv4.ip_forward", "", false},
		{"net.ipv4.conf.-x.rp_filter", "net.ipv4.conf.-x.rp_filter", true},
	}
	for _, tt := range tests {
		got, err := Canonical(tt.in)
		if (err == nil) != tt.ok || got != tt.want {
			t.Errorf("Canonical(%q) = %q, %v", tt.in, got, err)
		}
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		ok   bool
	}{
		{"default", DefaultConfig(), true},
		{"empty deny", Config{DropInPath: DefaultDropIn}, true},
		{"bad deny", Config{Deny: []string{"Kernel"}, DropInPath: DefaultDropIn}, false},
		{"relative path", Config{DropInPath: "etc/sysctl.d/x.conf"}, false},
		{"unclean path", Config{DropInPath: "/etc/sysctl.d/../x.conf"}, false},
		{"double slash", Config{DropInPath: "/etc/sysctl.d//x.conf"}, false},
		{"traversal root", Config{DropInPath: "/etc/sysctl.d/../../etc/shadow.conf"}, false},
		{"no .conf", Config{DropInPath: "/etc/sysctl.d/x"}, false},
		{"empty conf stem", Config{DropInPath: "/etc/sysctl.d/.conf"}, false},
		{"empty path", Config{DropInPath: ""}, false},
		{"root path", Config{DropInPath: "/"}, false},
		{"nul in path", Config{DropInPath: "/etc/sysctl.d/90\x00.conf"}, false},
		{"newline in path", Config{DropInPath: "/etc/sysctl.d/90\n.conf"}, false},
		{"cr in path", Config{DropInPath: "/etc/sysctl.d/90\r.conf"}, false},
		{"control in path", Config{DropInPath: "/etc/sysctl.d/90\x1b.conf"}, false},
		{"backslash in path", Config{DropInPath: `/etc/sysctl.d\..\x.conf`}, false},
	}
	for _, tt := range tests {
		if err := tt.cfg.Validate(); (err == nil) != tt.ok {
			t.Errorf("%s: %v", tt.name, err)
		}
		if _, err := New(t.TempDir(), tt.cfg); (err == nil) != tt.ok {
			t.Errorf("%s: New: %v", tt.name, err)
		}
	}
}

func TestValidateKeys(t *testing.T) {
	s, root := newTest(t)
	if err := os.Symlink(filepath.Join(root, "proc/sys/vm/swappiness"), filepath.Join(root, "proc/sys/vm/link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "proc/sys/vm"), filepath.Join(root, "proc/sys/net/symdir")); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		keys []string
		want string // error substring, "" = ok
	}{
		{"ok", []string{"net.ipv4.ip_forward", "vm/swappiness", "net.ipv4.conf.eth0/100.rp_filter"}, ""},
		{"empty", nil, "no sysctl keys"},
		{"unknown", []string{"net.ipv4.nope"}, "unknown sysctl key"},
		{"directory", []string{"net.ipv4"}, "not a parameter"},
		{"symlink", []string{"vm.link"}, "not a parameter"},
		{"symlink parent dir", []string{"net.symdir.swappiness"}, "not a parameter"},
		{"denied core_pattern", []string{"kernel.core_pattern"}, "denied"},
		{"denied modprobe slash", []string{"kernel/modprobe"}, "denied"},
		{"denied subtree", []string{"kernel.usermodehelper.bset"}, "denied"},
		{"denied binfmt", []string{"fs.binfmt_misc.register"}, "denied"},
		{"not denied prefix sibling", []string{"kernel.sched_autogroup_enabled"}, ""},
		{"duplicate after canonicalization", []string{"vm.swappiness", "vm/swappiness"}, "duplicate"},
		{"traversal", []string{"../../etc/shadow"}, "invalid sysctl key"},
		{"nul key", []string{"vm.swappiness\x00"}, "invalid sysctl key"},
		{"newline key", []string{"vm.swappiness\n"}, "invalid sysctl key"},
		{"too many", make([]string, MaxKeys+1), "too many"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := s.ValidateKeys(tt.keys)
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestCustomDenyList(t *testing.T) {
	root := fakeProc(t, fixtureParams)
	s, err := New(root, Config{Deny: []string{"vm"}, DropInPath: DefaultDropIn})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ValidateKeys([]string{"vm.swappiness"}); err == nil {
		t.Error("vm subtree must be denied")
	}
	if err := s.ValidateKeys([]string{"kernel.core_pattern"}); err != nil {
		t.Errorf("deny list replaces defaults: %v", err)
	}
}

func TestValidateValue(t *testing.T) {
	tests := []struct {
		v  string
		ok bool
	}{
		{"1", true},
		{"32768 60999", true},
		{"32768\t60999", true},
		{"bbr", true},
		{"", false},
		{"   ", false},
		{"\t  \t", false},
		{"1\nkernel.modprobe = /tmp/x", false},
		{"1\r", false},
		{"1\r2", false},
		{"1\v2", false},
		{"1\f2", false},
		{"a\x00", false},
		{"\x00a", false},
		{"a\x00b", false},
		{"\x01", false},
		{"\x1b[31m1", false},
		{"1\x7f", false},
		{"1\u0085", false},
		{"1\u2028", false},
		{"1\u202e", false},
		{"\xff", false},
		{strings.Repeat("1", MaxValueLen+1), false},
	}
	for _, tt := range tests {
		if err := ValidateValue("k", tt.v); (err == nil) != tt.ok {
			t.Errorf("ValidateValue(%q) = %v", tt.v, err)
		}
	}
}

func TestGet(t *testing.T) {
	s, _ := newTest(t)
	got, err := s.Get([]string{"net.ipv4.ip_local_port_range", "net/ipv4/ip_forward", "net.ipv4.conf.eth0/100.rp_filter"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"net.ipv4.ip_local_port_range": "32768 60999", "net/ipv4/ip_forward": "0", "net.ipv4.conf.eth0/100.rp_filter": "1"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v", got)
	}
	if _, err := s.Get([]string{"kernel.modprobe"}); err == nil {
		t.Error("denied key readable")
	}
}

func TestApply(t *testing.T) {
	tests := []struct {
		name      string
		existing  string // drop-in content before
		values    map[string]string
		persist   bool
		want      map[string]string
		wantDrop  string // "" = no drop-in
		wantErr   string
		failWrite string // parameter path suffix whose write fails
		unchanged map[string]string
	}{
		{
			name:   "live only",
			values: map[string]string{"net.ipv4.ip_forward": "1", "net.ipv4.ip_local_port_range": "1024   65000 "},
			want:   map[string]string{"net.ipv4.ip_forward": "1", "net.ipv4.ip_local_port_range": "1024 65000"},
		},
		{
			name:     "persist new",
			values:   map[string]string{"vm/swappiness": "10", "net.core.somaxconn": "8192"},
			persist:  true,
			want:     map[string]string{"vm/swappiness": "10", "net.core.somaxconn": "8192"},
			wantDrop: dropInHeader + "net.core.somaxconn = 8192\nvm.swappiness = 10\n",
		},
		{
			name:     "persist merges",
			existing: dropInHeader + "net.core.somaxconn = 1024\nvm.swappiness = 30\n; comment\n-net.ipv6.conf.all.disable_ipv6=1\ninvalid line\nBAD.key = 1\n",
			values:   map[string]string{"vm.swappiness": "5"},
			persist:  true,
			want:     map[string]string{"vm.swappiness": "5"},
			wantDrop: dropInHeader + "net.core.somaxconn = 1024\nnet.ipv6.conf.all.disable_ipv6 = 1\nvm.swappiness = 5\n",
		},
		{
			name:      "rollback on write failure",
			values:    map[string]string{"net.ipv4.ip_forward": "1", "vm.swappiness": "1"},
			persist:   true,
			failWrite: "vm/swappiness",
			wantErr:   "write vm.swappiness",
			unchanged: map[string]string{"net.ipv4.ip_forward": "0", "vm.swappiness": "60"},
		},
		{name: "denied", values: map[string]string{"kernel.core_pattern": "|/tmp/x"}, wantErr: "denied"},
		{name: "newline injection", values: map[string]string{"vm.swappiness": "1\nkernel.modprobe=/x"}, wantErr: "control character"},
		{name: "empty", values: map[string]string{}, wantErr: "no sysctl keys"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, root := newTest(t)
			drop := filepath.Join(root, DefaultDropIn)
			if tt.existing != "" {
				if err := os.MkdirAll(filepath.Dir(drop), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(drop, []byte(tt.existing), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tt.failWrite != "" {
				s.write = func(p, v string) error {
					if strings.HasSuffix(p, tt.failWrite) {
						return errors.New("read-only file system")
					}
					return writeParam(p, v)
				}
			}
			got, err := s.Apply(tt.values, tt.persist)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				if _, serr := os.Stat(drop); tt.existing == "" && serr == nil {
					t.Error("drop-in written despite failure")
				}
				if tt.unchanged != nil {
					cur, _ := s.Get(keysOf(tt.unchanged))
					if !reflect.DeepEqual(cur, tt.unchanged) {
						t.Errorf("after rollback %v, want %v", cur, tt.unchanged)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
			b, rerr := os.ReadFile(drop)
			if tt.wantDrop == "" {
				if rerr == nil {
					t.Errorf("unexpected drop-in %q", b)
				}
				return
			}
			if string(b) != tt.wantDrop {
				t.Errorf("drop-in\n%s\nwant\n%s", b, tt.wantDrop)
			}
			if fi, _ := os.Stat(drop); fi.Mode().Perm() != 0o644 {
				t.Errorf("mode %v", fi.Mode())
			}
		})
	}
}

func keysOf(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestDropInValuesMissing(t *testing.T) {
	s, _ := newTest(t)
	v, err := s.DropInValues()
	if err != nil || len(v) != 0 {
		t.Errorf("%v %v", v, err)
	}
}

func TestValidateValuesInvalidKeysAndValues(t *testing.T) {
	s, _ := newTest(t)
	tests := []struct {
		name    string
		values  map[string]string
		wantErr string
	}{
		{"nul key", map[string]string{"vm.swappiness\x00": "10"}, "invalid sysctl key"},
		{"newline key", map[string]string{"vm.swappiness\nkernel.modprobe": "10"}, "invalid sysctl key"},
		{"control key", map[string]string{"vm.\x1bswappiness": "10"}, "invalid sysctl key"},
		{"traversal key", map[string]string{"../etc/passwd": "10"}, "invalid sysctl key"},
		{"nul value", map[string]string{"vm.swappiness": "10\x00"}, "NUL"},
		{"cr value", map[string]string{"vm.swappiness": "10\rkernel.modprobe=/x"}, "control character"},
		{"newline value", map[string]string{"vm.swappiness": "10\nkernel.modprobe=/x"}, "control character"},
		{"esc value", map[string]string{"vm.swappiness": "\x1b[31m10"}, "control character"},
		{"del value", map[string]string{"vm.swappiness": "10\x7f"}, "control character"},
		{"too many keys", makeManyKeys(MaxKeys + 1), "too many sysctl keys"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := s.ValidateValues(tt.values)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("ValidateValues() err = %v, want substring %q", err, tt.wantErr)
			}
			if _, err := s.Apply(tt.values, false); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Apply() err = %v, want substring %q", err, tt.wantErr)
			}
		})
	}
}

func makeManyKeys(n int) map[string]string {
	m := make(map[string]string, n)
	const letters = "abcdefghijklmnopqrstuvwxyz"
	for i := 0; i < n; i++ {
		k := "a" + string([]byte{letters[i/26%26], letters[i%26]})
		m[k] = "1"
	}
	return m
}

func TestDropInPathTraversalAndSymlink(t *testing.T) {
	t.Run("mutated traversal and nul paths", func(t *testing.T) {
		for _, bad := range []string{
			"/etc/sysctl.d/../../etc/shadow.conf",
			"/etc/sysctl.d/90\x00.conf",
			"/etc/sysctl.d/90\n.conf",
			`/etc/sysctl.d\..\x.conf`,
			"/etc/sysctl.d/.conf",
			"relative/90.conf",
		} {
			s, _ := newTest(t)
			s.Cfg.DropInPath = bad
			if _, err := s.DropInValues(); err == nil {
				t.Errorf("DropInValues accepted %q", bad)
			}
			if _, err := s.Apply(map[string]string{"vm.swappiness": "10"}, true); err == nil {
				t.Errorf("Apply accepted bad drop_in_path %q", bad)
			}
			got, err := s.Get([]string{"vm.swappiness"})
			if err != nil || got["vm.swappiness"] != "60" {
				t.Errorf("after rejected drop_in_path %q: got=%v err=%v, want 60", bad, got, err)
			}
		}
	})

	t.Run("symlink drop-in file", func(t *testing.T) {
		s, root := newTest(t)
		target := filepath.Join(t.TempDir(), "victim.conf")
		if err := os.WriteFile(target, []byte("original = 1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		drop := filepath.Join(root, DefaultDropIn)
		if err := os.MkdirAll(filepath.Dir(drop), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, drop); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DropInValues(); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("DropInValues err = %v, want symlink error", err)
		}
		if _, err := s.Apply(map[string]string{"vm.swappiness": "10"}, true); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("Apply err = %v, want symlink error", err)
		}
		b, err := os.ReadFile(target)
		if err != nil || string(b) != "original = 1\n" {
			t.Fatalf("victim file modified: %q %v", b, err)
		}
		if got, err := s.Get([]string{"vm.swappiness"}); err != nil || got["vm.swappiness"] != "60" {
			t.Fatalf("live value modified despite invalid drop-in: %v %v", got, err)
		}
	})

	t.Run("symlink parent directory", func(t *testing.T) {
		s, root := newTest(t)
		outside := t.TempDir()
		etcDir := filepath.Join(root, "etc")
		if err := os.MkdirAll(etcDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(etcDir, "sysctl.d")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DropInValues(); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("DropInValues err = %v, want symlink error", err)
		}
		if _, err := s.Apply(map[string]string{"vm.swappiness": "10"}, true); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("Apply err = %v, want symlink error", err)
		}
		if _, err := os.Stat(filepath.Join(outside, "90-zenitdeck.conf")); err == nil {
			t.Fatal("drop-in written through symlinked parent directory")
		}
		if got, err := s.Get([]string{"vm.swappiness"}); err != nil || got["vm.swappiness"] != "60" {
			t.Fatalf("live value modified despite symlinked parent dir: %v %v", got, err)
		}
	})
}

func TestParseConfAndFormatConfHardening(t *testing.T) {
	in := strings.Join([]string{
		"# comment",
		"net.ipv4.ip_forward = 1\r",
		"net.core.somaxconn = 4096\t",
		"vm.swappiness = 10\x00bad",
		"vm.swappiness = 10\rkernel.modprobe=/tmp/x",
		"vm.swappiness = 10\v20",
		"vm.swappiness = \x1b[31m10",
		"vm.swappiness = \xff",
		"vm.swappiness = ",
		"net.ipv4.ip_forward\x00 = 0",
		"../etc/passwd = 1",
		"net.ipv4.ip_local_port_range = 32768\t60999",
	}, "\n")
	got := ParseConf(in)
	want := map[string]string{
		"net.ipv4.ip_forward":          "1",
		"net.core.somaxconn":           "4096",
		"net.ipv4.ip_local_port_range": "32768 60999",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseConf got %v, want %v", got, want)
	}

	formatted := FormatConf(map[string]string{
		"vm.swappiness":            "10",
		"vm.swappiness\x00bad":     "1",
		"../evil":                  "1",
		"net.ipv4.ip_forward":      "1\nkernel.modprobe=/tmp/x",
		"net.core.somaxconn":       "1024\x00",
		"net.ipv4.tcp_keepalive":   "60\r",
		"net.ipv4.conf.all.rp_flt": "\x1b[31m1",
	})
	wantFormatted := dropInHeader + "vm.swappiness = 10\n"
	if formatted != wantFormatted {
		t.Fatalf("FormatConf =\n%q\nwant\n%q", formatted, wantFormatted)
	}
}

func TestApplyContextRollbackOnCanceledCtx(t *testing.T) {
	type ctxKey struct{}

	t.Run("writeCtx observes detached context with timeout on rollback", func(t *testing.T) {
		s, root := newTest(t)
		parent, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "trace-1"))
		defer cancel()

		var rollbackCalled bool
		s.writeCtx = func(ctx context.Context, p, v string) error {
			if strings.HasSuffix(p, "vm/swappiness") {
				cancel()
				return ctx.Err()
			}
			if strings.HasSuffix(p, "net/ipv4/ip_forward") && v == "0" {
				rollbackCalled = true
				if err := ctx.Err(); err != nil {
					t.Errorf("rollback context already canceled: %v", err)
				}
				deadline, ok := ctx.Deadline()
				if !ok {
					t.Error("rollback context missing deadline")
				} else if rem := time.Until(deadline); rem <= 0 || rem > rollbackTimeout {
					t.Errorf("rollback deadline remaining = %v, want in (0, %v]", rem, rollbackTimeout)
				}
				if got := ctx.Value(ctxKey{}); got != "trace-1" {
					t.Errorf("rollback context lost parent value: %v", got)
				}
			}
			return writeParam(p, v)
		}

		_, err := s.ApplyContext(parent, map[string]string{
			"net.ipv4.ip_forward": "1",
			"vm.swappiness":       "10",
		}, true)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if !rollbackCalled {
			t.Fatal("rollback write was not invoked")
		}
		cur, err := s.Get([]string{"net.ipv4.ip_forward", "vm.swappiness"})
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"net.ipv4.ip_forward": "0", "vm.swappiness": "60"}
		if !reflect.DeepEqual(cur, want) {
			t.Fatalf("after rollback %v, want %v", cur, want)
		}
		if _, err := os.Stat(filepath.Join(root, DefaultDropIn)); err == nil {
			t.Fatal("drop-in written despite failed apply")
		}
	})

	t.Run("write hook still rolls back after caller cancels context", func(t *testing.T) {
		s, _ := newTest(t)
		parent, cancel := context.WithCancel(context.Background())
		defer cancel()

		var rollbackCalled bool
		s.write = func(p, v string) error {
			if strings.HasSuffix(p, "vm/swappiness") {
				cancel()
				return errors.New("read-only file system")
			}
			if strings.HasSuffix(p, "net/ipv4/ip_forward") && v == "0" {
				rollbackCalled = true
			}
			return writeParam(p, v)
		}

		_, err := s.ApplyContext(parent, map[string]string{
			"net.ipv4.ip_forward": "1",
			"vm.swappiness":       "10",
		}, false)
		if err == nil || !strings.Contains(err.Error(), "write vm.swappiness") {
			t.Fatalf("err = %v, want write vm.swappiness", err)
		}
		if !rollbackCalled {
			t.Fatal("rollback write was aborted by canceled caller context")
		}
		cur, err := s.Get([]string{"net.ipv4.ip_forward", "vm.swappiness"})
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"net.ipv4.ip_forward": "0", "vm.swappiness": "60"}
		if !reflect.DeepEqual(cur, want) {
			t.Fatalf("after rollback %v, want %v", cur, want)
		}
	})

	t.Run("already canceled context fails before any writes", func(t *testing.T) {
		s, root := newTest(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		wrote := false
		s.write = func(p, v string) error {
			wrote = true
			return writeParam(p, v)
		}

		_, err := s.ApplyContext(ctx, map[string]string{"net.ipv4.ip_forward": "1"}, true)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if wrote {
			t.Fatal("ApplyContext wrote despite already-canceled context")
		}
		if _, err := os.Stat(filepath.Join(root, DefaultDropIn)); err == nil {
			t.Fatal("drop-in written despite canceled context")
		}
	})

	t.Run("direct rollback succeeds with expired deadline and canceled context", func(t *testing.T) {
		s, root := newTest(t)
		p1 := filepath.Join(root, "proc/sys/net/ipv4/ip_forward")
		p2 := filepath.Join(root, "proc/sys/vm/swappiness")
		if err := writeParam(p1, "1"); err != nil {
			t.Fatal(err)
		}
		if err := writeParam(p2, "10"); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()

		var order []string
		s.writeCtx = func(rctx context.Context, p, v string) error {
			if err := rctx.Err(); err != nil {
				t.Errorf("rollback context error: %v", err)
			}
			deadline, ok := rctx.Deadline()
			if !ok || time.Until(deadline) <= 0 {
				t.Errorf("expected fresh future rollback deadline, got ok=%v deadline=%v", ok, deadline)
			}
			order = append(order, filepath.Base(p)+"="+v)
			return writeParam(p, v)
		}

		baseErr := errors.New("boom")
		err := s.rollback(ctx, baseErr, []written{
			{path: p1, old: "0"},
			{path: p2, old: "60"},
		})
		if !errors.Is(err, baseErr) {
			t.Fatalf("err = %v, want %v", err, baseErr)
		}
		wantOrder := []string{"swappiness=60", "ip_forward=0"}
		if !reflect.DeepEqual(order, wantOrder) {
			t.Fatalf("rollback order = %v, want %v", order, wantOrder)
		}
		cur, err := s.Get([]string{"net.ipv4.ip_forward", "vm.swappiness"})
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"net.ipv4.ip_forward": "0", "vm.swappiness": "60"}
		if !reflect.DeepEqual(cur, want) {
			t.Fatalf("after rollback %v, want %v", cur, want)
		}
	})

	t.Run("nil context", func(t *testing.T) {
		s, _ := newTest(t)
		var nilCtx context.Context
		got, err := s.ApplyContext(nilCtx, map[string]string{"net.ipv4.ip_forward": "1"}, false)
		if err != nil || got["net.ipv4.ip_forward"] != "1" {
			t.Fatalf("ApplyContext(nil) = %v, %v", got, err)
		}
	})
}

func TestConcurrentApplyAndGet(t *testing.T) {
	s, _ := newTest(t)
	keys := []string{"net.ipv4.ip_forward", "vm.swappiness"}
	pairA := map[string]string{"net.ipv4.ip_forward": "0", "vm.swappiness": "60"}
	pairB := map[string]string{"net.ipv4.ip_forward": "1", "vm.swappiness": "10"}

	// Seed drop-in with pairA so readers always observe a consistent pair.
	if _, err := s.Apply(pairA, true); err != nil {
		t.Fatal(err)
	}

	consistent := func(m map[string]string) bool {
		return reflect.DeepEqual(m, pairA) || reflect.DeepEqual(m, pairB)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	reportErr := func(err error) {
		select {
		case errCh <- err:
		default:
		}
	}

	// Writers alternate between two consistent pairs with persistence enabled.
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				target := pairA
				if (id+i)%2 == 1 {
					target = pairB
				}
				got, err := s.ApplyContext(context.Background(), target, true)
				if err != nil {
					reportErr(err)
					return
				}
				if !reflect.DeepEqual(got, target) {
					reportErr(errors.New("apply returned inconsistent values"))
					return
				}
			}
		}(w)
	}

	// Readers must never observe a torn pair across the two parameters.
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				got, err := s.Get(keys)
				if err != nil {
					reportErr(err)
					return
				}
				if !consistent(got) {
					reportErr(errors.New("observed torn live sysctl pair"))
					return
				}
			}
		}()
	}

	// Drop-in readers must never observe a torn or partially written drop-in.
	for r := 0; r < 2; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				got, err := s.DropInValues()
				if err != nil {
					reportErr(err)
					return
				}
				if !consistent(got) {
					reportErr(errors.New("observed torn drop-in pair"))
					return
				}
			}
		}()
	}

	// Concurrent validators must not race with applies/reads.
	for v := 0; v < 2; v++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				if err := s.ValidateKeys(keys); err != nil {
					reportErr(err)
					return
				}
				if err := s.ValidateValues(pairB); err != nil {
					reportErr(err)
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	live, err := s.Get(keys)
	if err != nil {
		t.Fatal(err)
	}
	drop, err := s.DropInValues()
	if err != nil {
		t.Fatal(err)
	}
	if !consistent(live) || !reflect.DeepEqual(live, drop) {
		t.Fatalf("final state inconsistent: live=%v drop=%v", live, drop)
	}
}

func TestConcurrentRollbackIsolation(t *testing.T) {
	s, _ := newTest(t)
	keys := []string{"net.ipv4.ip_forward", "vm.swappiness"}
	want := map[string]string{"net.ipv4.ip_forward": "0", "vm.swappiness": "60"}

	// Pause briefly after writing the first key before failing the second key
	// so any missing mutex lock would expose the half-applied state to readers.
	s.write = func(p, v string) error {
		if strings.HasSuffix(p, "vm/swappiness") {
			time.Sleep(time.Millisecond)
			return errors.New("injected failure")
		}
		return writeParam(p, v)
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 16)

	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				got, err := s.Get(keys)
				if err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
				if !reflect.DeepEqual(got, want) {
					select {
					case errCh <- errors.New("reader observed uncommitted state during rollback"):
					default:
					}
					return
				}
			}
		}()
	}

	for i := 0; i < 10; i++ {
		if _, err := s.Apply(map[string]string{"net.ipv4.ip_forward": "1", "vm.swappiness": "10"}, false); err == nil {
			t.Fatal("expected injected write failure")
		}
	}
	close(done)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}
