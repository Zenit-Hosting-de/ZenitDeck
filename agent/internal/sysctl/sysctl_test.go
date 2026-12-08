package sysctl

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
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
		{"no .conf", Config{DropInPath: "/etc/sysctl.d/x"}, false},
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
		{"denied core_pattern", []string{"kernel.core_pattern"}, "denied"},
		{"denied modprobe slash", []string{"kernel/modprobe"}, "denied"},
		{"denied subtree", []string{"kernel.usermodehelper.bset"}, "denied"},
		{"denied binfmt", []string{"fs.binfmt_misc.register"}, "denied"},
		{"not denied prefix sibling", []string{"kernel.sched_autogroup_enabled"}, ""},
		{"duplicate after canonicalization", []string{"vm.swappiness", "vm/swappiness"}, "duplicate"},
		{"traversal", []string{"../../etc/shadow"}, "invalid sysctl key"},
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
		{"1\nkernel.modprobe = /tmp/x", false},
		{"1\r", false},
		{"a\x00", false},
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
