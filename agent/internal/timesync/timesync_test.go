package timesync

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"
)

// fakeRunner returns canned results keyed by "prog arg1 arg2 ..." (program
// base name). Unknown commands fail with exit 127; several results for one
// key are returned in order, the last one repeats.
type fakeRunner struct {
	mu    sync.Mutex
	resp  map[string][]pkgmgr.Result
	calls []string
}

func newFake() *fakeRunner { return &fakeRunner{resp: map[string][]pkgmgr.Result{}} }

func (f *fakeRunner) on(key string, r ...pkgmgr.Result) *fakeRunner {
	f.resp[key] = append(f.resp[key], r...)
	return f
}

func (f *fakeRunner) Run(_ context.Context, c pkgmgr.Command) (pkgmgr.Result, error) {
	if !filepath.IsAbs(c.Path) {
		return pkgmgr.Result{}, errors.New("relative path")
	}
	key := strings.TrimSpace(filepath.Base(c.Path) + " " + strings.Join(c.Args, " "))
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, key)
	rs := f.resp[key]
	if len(rs) == 0 {
		return pkgmgr.Result{ExitCode: 127}, nil
	}
	r := rs[0]
	if len(rs) > 1 {
		f.resp[key] = rs[1:]
	}
	return r, nil
}

func (f *fakeRunner) called(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == key {
			n++
		}
	}
	return n
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func ok(stdout string) pkgmgr.Result { return pkgmgr.Result{Stdout: stdout} }

var fail = pkgmgr.Result{ExitCode: 3}

func writeFile(t *testing.T, root, p, content string) {
	t.Helper()
	full := filepath.Join(root, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, root, p string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, p))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// newTS creates a root with the given programs, files and runner.
func newTS(t *testing.T, r *fakeRunner, progs []string, files map[string]string) (*TimeSync, string) {
	t.Helper()
	root := t.TempDir()
	for _, p := range progs {
		full := filepath.Join(root, "/usr/bin", p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("#!/bin/false\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for p, c := range files {
		writeFile(t, root, p, c)
	}
	ts, err := New(&pkgmgr.System{Root: root, Runner: r}, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	return ts, root
}

const (
	tracking      = "chronyc -c tracking"
	sources       = "chronyc -c -n sources"
	timesyncdUp   = "systemctl is-active --quiet systemd-timesyncd.service"
	ntpq          = "ntpq -pn"
	tdShow        = "timedatectl show -p NTPSynchronized -p Timezone"
	tdShowSync    = "timedatectl show-timesync -p SystemNTPServers -p LinkNTPServers -p FallbackNTPServers"
	tdSyncStatus  = "timedatectl timesync-status"
	allTimeProgs  = "chronyc systemctl ntpq timedatectl"
	berlinLink    = "../usr/share/zoneinfo/Europe/Berlin"
	defaultChrony = "/etc/chrony/chrony.conf"
)

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-12 }

func TestStatus(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T) *fakeRunner
		files   map[string]string
		link    bool // /etc/localtime -> zoneinfo/Europe/Berlin
		want    Status
		wantErr bool
	}{
		{
			name: "chrony debian with confdir and sourcedir",
			setup: func(t *testing.T) *fakeRunner {
				return newFake().on(tracking, ok(fixture(t, "chronyc_tracking.csv"))).on(tdShow, ok(fixture(t, "timedatectl_show.txt")))
			},
			files: map[string]string{
				defaultChrony:                         fixture(t, "chrony_debian.conf"),
				"/etc/chrony/conf.d/zenitdeck.conf":   "server ntp1.example.com iburst\n",
				"/etc/chrony/sources.d/local.sources": "server 192.0.2.99 iburst\n",
				"/etc/chrony/conf.d/ignored.txt":      "server not.included\n",
			},
			link: true,
			want: Status{Service: ServiceChrony, Synchronized: true, OffsetSeconds: 0.000012345,
				Servers: []string{"ntp1.example.com", "2.debian.pool.ntp.org", "192.0.2.99"}, Timezone: "Europe/Berlin"},
		},
		{
			name: "chrony unsynchronised, servers from chronyc",
			setup: func(t *testing.T) *fakeRunner {
				return newFake().on(tracking, ok(fixture(t, "chronyc_tracking_unsync.csv"))).on(sources, ok(fixture(t, "chronyc_sources.csv")))
			},
			files: map[string]string{"/etc/timezone": "Etc/UTC\n"},
			want:  Status{Service: ServiceChrony, Servers: []string{"192.0.2.1", "192.0.2.2"}, Timezone: "Etc/UTC"},
		},
		{
			name: "chrony garbage",
			setup: func(*testing.T) *fakeRunner {
				return newFake().on(tracking, ok("garbage"))
			},
			wantErr: true,
		},
		{
			name: "timesyncd",
			setup: func(t *testing.T) *fakeRunner {
				return newFake().on(tracking, fail).on(timesyncdUp, ok("")).
					on(tdShow, ok(fixture(t, "timedatectl_show.txt"))).
					on(tdShowSync, ok(fixture(t, "timedatectl_show_timesync.txt"))).
					on(tdSyncStatus, ok(fixture(t, "timedatectl_timesync_status.txt")))
			},
			want: Status{Service: ServiceTimesyncd, Synchronized: true, OffsetSeconds: 0.001264,
				Servers: []string{"192.0.2.53"}, Timezone: "Europe/Berlin"},
		},
		{
			name: "ntpd",
			setup: func(t *testing.T) *fakeRunner {
				return newFake().on(tracking, fail).on(timesyncdUp, fail).on(ntpq, ok(fixture(t, "ntpq_pn.txt")))
			},
			files: map[string]string{"/etc/ntpsec/ntp.conf": fixture(t, "ntp.conf")},
			want: Status{Service: ServiceNTPd, Synchronized: true, OffsetSeconds: 0.0025,
				Servers: []string{"0.debian.pool.ntp.org", "192.0.2.21"}},
		},
		{
			name: "none",
			setup: func(*testing.T) *fakeRunner {
				return newFake().on(tracking, fail).on(timesyncdUp, fail).on(ntpq, fail).on(tdShow, ok("NTPSynchronized=no\nTimezone=America/New_York\n"))
			},
			want: Status{Service: ServiceNone, Timezone: "America/New_York"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := tt.setup(t)
			ts, root := newTS(t, r, strings.Fields(allTimeProgs), tt.files)
			if tt.link {
				if err := os.MkdirAll(filepath.Join(root, "etc"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(berlinLink, filepath.Join(root, "etc/localtime")); err != nil {
					t.Fatal(err)
				}
			}
			got, err := ts.Status(context.Background())
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v (calls %v)", err, r.calls)
			}
			if tt.wantErr {
				return
			}
			if got.Service != tt.want.Service || got.Synchronized != tt.want.Synchronized ||
				!approx(got.OffsetSeconds, tt.want.OffsetSeconds) || got.Timezone != tt.want.Timezone ||
				!reflect.DeepEqual(got.Servers, tt.want.Servers) {
				t.Errorf("got  %+v\nwant %+v", *got, tt.want)
			}
		})
	}
}

func TestStatusNoPrograms(t *testing.T) {
	ts, _ := newTS(t, newFake(), nil, nil)
	got, err := ts.Status(context.Background())
	if err != nil || got.Service != ServiceNone {
		t.Errorf("%+v %v", got, err)
	}
}

func TestValidateServers(t *testing.T) {
	tests := []struct {
		servers []string
		ok      bool
	}{
		{[]string{"ntp1.example.com", "192.0.2.1", "2001:db8::1", "time.example.com."}, true},
		{[]string{"NTP.Example.COM"}, true},
		{nil, false},
		{[]string{"a", "A"}, false},
		{[]string{"-oFoo"}, false},
		{[]string{"ntp example"}, false},
		{[]string{"ntp.example.com\nserver evil"}, false},
		{[]string{"ntp_1.example.com"}, false},
		{[]string{"fe80::1%eth0"}, false},
		{[]string{"a..b"}, false},
		{[]string{strings.Repeat("a", 64) + ".com"}, false},
		{strings.Fields("a b c d e f g h i j k"), false},
	}
	for _, tt := range tests {
		if err := ValidateServers(tt.servers); (err == nil) != tt.ok {
			t.Errorf("%q: %v", tt.servers, err)
		}
	}
}

func TestConfigValidate(t *testing.T) {
	mod := func(f func(*Config)) Config { c := DefaultConfig(); f(&c); return c }
	tests := []struct {
		name string
		cfg  Config
		ok   bool
	}{
		{"default", DefaultConfig(), true},
		{"relative chrony", mod(func(c *Config) { c.ChronyConfigs = []string{"etc/chrony.conf"} }), false},
		{"no chrony configs", mod(func(c *Config) { c.ChronyConfigs = nil }), false},
		{"bad unit", mod(func(c *Config) { c.ChronyUnits = []string{"chrony; reboot"} }), false},
		{"no units", mod(func(c *Config) { c.ChronyUnits = nil }), false},
		{"timesyncd suffix", mod(func(c *Config) { c.TimesyncdDropIn = "/etc/systemd/timesyncd.conf.d/x" }), false},
		{"timeout", mod(func(c *Config) { c.CommandTimeoutSeconds = 0 }), false},
		{"root drop-in", mod(func(c *Config) { c.ChronyDropIn = "/" }), false},
	}
	for _, tt := range tests {
		if err := tt.cfg.Validate(); (err == nil) != tt.ok {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
}

func TestRewriteChronyMain(t *testing.T) {
	in := "pool 2.rocky.pool.ntp.org iburst\n  server 192.0.2.10 iburst\nmakestep 1.0 3\n"
	want := disabledPrefix + "pool 2.rocky.pool.ntp.org iburst\n" + disabledPrefix + "  server 192.0.2.10 iburst\nmakestep 1.0 3\n" +
		"# Added by ZenitDeck: managed time servers.\ninclude /etc/chrony.d/zenitdeck.conf\n"
	got := RewriteChronyMain(in, "/etc/chrony.d/zenitdeck.conf")
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	// Idempotent.
	if again := RewriteChronyMain(got, "/etc/chrony.d/zenitdeck.conf"); again != got {
		t.Errorf("not idempotent:\n%s", again)
	}
	// Without include (confdir case).
	if got := RewriteChronyMain("server a\n", ""); got != disabledPrefix+"server a\n" {
		t.Errorf("got %q", got)
	}
}

func TestConfigure(t *testing.T) {
	servers := []string{"ntp1.example.com", "192.0.2.1"}
	tests := []struct {
		name      string
		runner    func(t *testing.T) *fakeRunner
		files     map[string]string
		units     []string // unit files present in /usr/lib/systemd/system
		wantFiles map[string]string
		absent    []string
		restart   string
		wantErr   string
	}{
		{
			name: "chrony debian confdir",
			runner: func(t *testing.T) *fakeRunner {
				return newFake().on(tracking, ok(fixture(t, "chronyc_tracking.csv"))).on("systemctl restart chrony.service", ok(""))
			},
			files: map[string]string{defaultChrony: fixture(t, "chrony_debian.conf")},
			units: []string{"chrony.service"},
			wantFiles: map[string]string{
				"/etc/chrony/conf.d/zenitdeck.conf": managedHeader + "server ntp1.example.com iburst\nserver 192.0.2.1 iburst\n",
				defaultChrony:                       strings.Replace(fixture(t, "chrony_debian.conf"), "pool 2.debian", disabledPrefix+"pool 2.debian", 1),
			},
			absent:  []string{"/etc/chrony.d/zenitdeck.conf"},
			restart: "systemctl restart chrony.service",
		},
		{
			name: "chrony rhel include",
			runner: func(t *testing.T) *fakeRunner {
				return newFake().on(tracking, ok(fixture(t, "chronyc_tracking.csv"))).on("systemctl restart chronyd.service", ok(""))
			},
			files: map[string]string{"/etc/chrony.conf": fixture(t, "chrony_rhel.conf")},
			units: []string{"chronyd.service"},
			wantFiles: map[string]string{
				"/etc/chrony.d/zenitdeck.conf": managedHeader + "server ntp1.example.com iburst\nserver 192.0.2.1 iburst\n",
				"/etc/chrony.conf": strings.NewReplacer("pool 2.rocky", disabledPrefix+"pool 2.rocky", "server 192.0.2.10", disabledPrefix+"server 192.0.2.10").
					Replace(fixture(t, "chrony_rhel.conf")) + "# Added by ZenitDeck: managed time servers.\ninclude /etc/chrony.d/zenitdeck.conf\n",
			},
			restart: "systemctl restart chronyd.service",
		},
		{
			name: "timesyncd",
			runner: func(*testing.T) *fakeRunner {
				return newFake().on(tracking, fail).on(timesyncdUp, ok("")).on("systemctl restart systemd-timesyncd.service", ok(""))
			},
			wantFiles: map[string]string{
				"/etc/systemd/timesyncd.conf.d/90-zenitdeck.conf": managedHeader + "[Time]\nNTP=ntp1.example.com 192.0.2.1\n",
			},
			restart: "systemctl restart systemd-timesyncd.service",
		},
		{
			name: "restart fails restores files",
			runner: func(t *testing.T) *fakeRunner {
				return newFake().on(tracking, ok(fixture(t, "chronyc_tracking.csv"))).on("systemctl restart chronyd.service", pkgmgr.Result{ExitCode: 1, Stderr: "Job failed"})
			},
			files:     map[string]string{"/etc/chrony.conf": fixture(t, "chrony_rhel.conf")},
			wantFiles: map[string]string{"/etc/chrony.conf": fixture(t, "chrony_rhel.conf")},
			absent:    []string{"/etc/chrony.d/zenitdeck.conf"},
			restart:   "systemctl restart chronyd.service",
			wantErr:   "previous configuration restored",
		},
		{
			name: "ntpd unsupported",
			runner: func(t *testing.T) *fakeRunner {
				return newFake().on(tracking, fail).on(timesyncdUp, fail).on(ntpq, ok(fixture(t, "ntpq_pn.txt")))
			},
			wantErr: "not supported",
		},
		{
			name:    "chrony without config",
			runner:  func(t *testing.T) *fakeRunner { return newFake().on(tracking, ok(fixture(t, "chronyc_tracking.csv"))) },
			wantErr: "configuration file not found",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := tt.runner(t)
			files := map[string]string{}
			for k, v := range tt.files {
				files[k] = v
			}
			for _, u := range tt.units {
				files["/usr/lib/systemd/system/"+u] = "[Unit]\n"
			}
			ts, root := newTS(t, r, strings.Fields(allTimeProgs), files)
			st, err := ts.Configure(context.Background(), servers)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			} else if st == nil || st.Service == "" {
				t.Errorf("status %+v", st)
			}
			for p, want := range tt.wantFiles {
				if got := readFile(t, root, p); got != want {
					t.Errorf("%s:\n%s\nwant\n%s", p, got, want)
				}
			}
			for _, p := range tt.absent {
				if _, err := os.Stat(filepath.Join(root, p)); err == nil {
					t.Errorf("%s must not exist", p)
				}
			}
			if tt.restart != "" && r.called(tt.restart) == 0 {
				t.Errorf("no %q in %v", tt.restart, r.calls)
			}
		})
	}
	// Invalid servers never touch the system.
	r := newFake()
	ts, _ := newTS(t, r, nil, nil)
	if _, err := ts.Configure(context.Background(), []string{"-x"}); err == nil || len(r.calls) != 0 {
		t.Errorf("err %v calls %v", err, r.calls)
	}
}

func TestParsers(t *testing.T) {
	if _, ok := ParseTimesyncOffset("Offset: bogus"); ok {
		t.Error("bogus offset parsed")
	}
	if off, ok := ParseTimesyncOffset("       Offset: +250us\n"); !ok || !approx(off, -0.00025) {
		t.Errorf("offset %v %v", off, ok)
	}
	if _, err := ParseChronyTracking("a,b,c"); err == nil {
		t.Error("short tracking accepted")
	}
	if got := TimesyncdServers(map[string]string{"SystemNTPServers": "a b a", "LinkNTPServers": "c"}); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("servers %v", got)
	}
	if got := TimesyncdServers(map[string]string{}); got != nil {
		t.Errorf("servers %v", got)
	}
	synced, _, _ := ParseNTPQ(" 192.0.2.1 .INIT. 16 u - 64 0 0.000 +0.000 0.000\n")
	if synced {
		t.Error("ntpq without system peer is not synchronized")
	}
}
