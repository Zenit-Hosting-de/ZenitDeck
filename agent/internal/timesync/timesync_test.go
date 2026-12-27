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
	"sync/atomic"
	"testing"
	"time"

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

// hookRunner lets tests inspect the context and enforce concurrency assertions
// for each command invocation.
type hookRunner struct {
	fn func(ctx context.Context, c pkgmgr.Command) (pkgmgr.Result, error)
}

func (h hookRunner) Run(ctx context.Context, c pkgmgr.Command) (pkgmgr.Result, error) {
	return h.fn(ctx, c)
}

func TestConfigureSerializesConcurrentCalls(t *testing.T) {
	var (
		active    atomic.Int32
		maxActive atomic.Int32
		restarts  atomic.Int32
		mu        sync.Mutex
		written   []string
	)
	var root string
	trackCSV := fixture(t, "chronyc_tracking.csv")
	r := hookRunner{fn: func(ctx context.Context, c pkgmgr.Command) (pkgmgr.Result, error) {
		key := strings.TrimSpace(filepath.Base(c.Path) + " " + strings.Join(c.Args, " "))
		switch key {
		case tracking:
			return ok(trackCSV), nil
		case "systemctl restart chronyd.service":
			cur := active.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer active.Add(-1)
			restarts.Add(1)
			// Yield briefly to expose any overlapping Configure execution.
			time.Sleep(15 * time.Millisecond)
			if data, err := os.ReadFile(filepath.Join(root, "/etc/chrony.d/zenitdeck.conf")); err == nil {
				mu.Lock()
				written = append(written, string(data))
				mu.Unlock()
			}
			return ok(""), nil
		default:
			return pkgmgr.Result{ExitCode: 127}, nil
		}
	}}
	var ts *TimeSync
	ts, root = newTS(t, newFake(), strings.Fields(allTimeProgs), map[string]string{
		"/etc/chrony.conf": fixture(t, "chrony_rhel.conf"),
	})
	ts.Sys.Runner = r

	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers*2)
	for i := 0; i < workers; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			srv := "ntp" + string(rune('a'+i)) + ".example.com"
			if _, err := ts.Configure(context.Background(), []string{srv}); err != nil {
				errs <- err
			}
		}(i)
		go func() {
			defer wg.Done()
			if _, err := ts.Status(context.Background()); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent call failed: %v", err)
	}
	if got := maxActive.Load(); got != 1 {
		t.Fatalf("expected serialized restart (maxActive=1), got %d", got)
	}
	if got := restarts.Load(); got != workers {
		t.Fatalf("expected %d restarts, got %d", workers, got)
	}
	if len(written) != workers {
		t.Fatalf("expected %d drop-in observations, got %d", workers, len(written))
	}
	// Final drop-in must match one complete managed configuration (never torn).
	final := readFile(t, root, "/etc/chrony.d/zenitdeck.conf")
	if !strings.HasPrefix(final, managedHeader+"server ntp") || !strings.HasSuffix(final, ".example.com iburst\n") {
		t.Fatalf("corrupted final drop-in: %q", final)
	}
}

func TestConfigureRollbackWithCanceledContext(t *testing.T) {
	trackCSV := fixture(t, "chronyc_tracking.csv")
	origConf := fixture(t, "chrony_rhel.conf")
	servers := []string{"ntp1.example.com", "192.0.2.1"}

	t.Run("canceled during restart", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var (
			restartCalls atomic.Int32
			rollbackErr  error
			hasDeadline  bool
			remaining    time.Duration
		)
		ts, root := newTS(t, newFake(), strings.Fields(allTimeProgs), map[string]string{
			"/etc/chrony.conf": origConf,
		})
		ts.Sys.Runner = hookRunner{fn: func(cctx context.Context, c pkgmgr.Command) (pkgmgr.Result, error) {
			key := strings.TrimSpace(filepath.Base(c.Path) + " " + strings.Join(c.Args, " "))
			switch key {
			case tracking:
				return ok(trackCSV), nil
			case "systemctl restart chronyd.service":
				n := restartCalls.Add(1)
				if n == 1 {
					cancel()
					return pkgmgr.Result{}, cctx.Err()
				}
				rollbackErr = cctx.Err()
				var dl time.Time
				dl, hasDeadline = cctx.Deadline()
				if hasDeadline {
					remaining = time.Until(dl)
				}
				// Verify previous files were restored before rollback restart.
				if got := readFile(t, root, "/etc/chrony.conf"); got != origConf {
					t.Errorf("chrony.conf not restored before rollback restart:\n%s", got)
				}
				if _, err := os.Stat(filepath.Join(root, "/etc/chrony.d/zenitdeck.conf")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("drop-in still exists before rollback restart: %v", err)
				}
				return ok(""), nil
			default:
				return pkgmgr.Result{ExitCode: 127}, nil
			}
		}}

		_, err := ts.Configure(ctx, servers)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if !strings.Contains(err.Error(), "previous configuration restored") {
			t.Fatalf("err = %v, want restored message", err)
		}
		if restartCalls.Load() != 2 {
			t.Fatalf("expected 2 restart calls, got %d", restartCalls.Load())
		}
		if rollbackErr != nil {
			t.Fatalf("rollback restart received canceled context: %v", rollbackErr)
		}
		if !hasDeadline || remaining <= 0 || remaining > 35*time.Second {
			t.Fatalf("unexpected rollback deadline: hasDeadline=%v remaining=%v", hasDeadline, remaining)
		}
	})

	t.Run("deadline exceeded during restart", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		var (
			restartCalls atomic.Int32
			rollbackErr  error
			hasDeadline  bool
		)
		ts, root := newTS(t, newFake(), strings.Fields(allTimeProgs), map[string]string{
			"/etc/chrony.conf": origConf,
		})
		ts.Sys.Runner = hookRunner{fn: func(cctx context.Context, c pkgmgr.Command) (pkgmgr.Result, error) {
			key := strings.TrimSpace(filepath.Base(c.Path) + " " + strings.Join(c.Args, " "))
			switch key {
			case tracking:
				return ok(trackCSV), nil
			case "systemctl restart chronyd.service":
				if restartCalls.Add(1) == 1 {
					<-cctx.Done()
					return pkgmgr.Result{}, cctx.Err()
				}
				rollbackErr = cctx.Err()
				dl, hasDL := cctx.Deadline()
				hasDeadline = hasDL && time.Until(dl) > 10*time.Second
				return ok(""), nil
			default:
				return pkgmgr.Result{ExitCode: 127}, nil
			}
		}}

		_, err := ts.Configure(ctx, servers)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		if restartCalls.Load() != 2 {
			t.Fatalf("expected 2 restart calls, got %d", restartCalls.Load())
		}
		if rollbackErr != nil || !hasDeadline {
			t.Fatalf("rollback context invalid: err=%v hasDeadline=%v", rollbackErr, hasDeadline)
		}
		if got := readFile(t, root, "/etc/chrony.conf"); got != origConf {
			t.Fatalf("chrony.conf not restored:\n%s", got)
		}
	})

	t.Run("rollback restart error surfaced", func(t *testing.T) {
		var restartCalls atomic.Int32
		ts, _ := newTS(t, newFake(), strings.Fields(allTimeProgs), map[string]string{
			"/etc/chrony.conf": origConf,
		})
		ts.Sys.Runner = hookRunner{fn: func(_ context.Context, c pkgmgr.Command) (pkgmgr.Result, error) {
			key := strings.TrimSpace(filepath.Base(c.Path) + " " + strings.Join(c.Args, " "))
			switch key {
			case tracking:
				return ok(trackCSV), nil
			case "systemctl restart chronyd.service":
				if restartCalls.Add(1) == 1 {
					return pkgmgr.Result{ExitCode: 1, Stderr: "first failure"}, nil
				}
				return pkgmgr.Result{ExitCode: 2, Stderr: "rollback failure"}, nil
			default:
				return pkgmgr.Result{ExitCode: 127}, nil
			}
		}}
		_, err := ts.Configure(context.Background(), servers)
		if err == nil || !strings.Contains(err.Error(), "previous configuration restored") || !strings.Contains(err.Error(), "rollback restart failed") {
			t.Fatalf("unexpected err: %v", err)
		}
	})

	t.Run("already canceled context skips mutation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var called atomic.Int32
		ts, root := newTS(t, newFake(), strings.Fields(allTimeProgs), map[string]string{
			"/etc/chrony.conf": origConf,
		})
		ts.Sys.Runner = hookRunner{fn: func(_ context.Context, _ pkgmgr.Command) (pkgmgr.Result, error) {
			called.Add(1)
			return ok(""), nil
		}}
		_, err := ts.Configure(ctx, servers)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if called.Load() != 0 {
			t.Fatalf("expected 0 runner calls, got %d", called.Load())
		}
		if got := readFile(t, root, "/etc/chrony.conf"); got != origConf {
			t.Fatalf("chrony.conf modified:\n%s", got)
		}
	})

	t.Run("canceled while waiting on mutex", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		var restarts atomic.Int32
		ts, root := newTS(t, newFake(), strings.Fields(allTimeProgs), map[string]string{
			"/etc/chrony.conf": origConf,
		})
		ts.Sys.Runner = hookRunner{fn: func(_ context.Context, c pkgmgr.Command) (pkgmgr.Result, error) {
			key := strings.TrimSpace(filepath.Base(c.Path) + " " + strings.Join(c.Args, " "))
			switch key {
			case tracking:
				return ok(trackCSV), nil
			case "systemctl restart chronyd.service":
				if restarts.Add(1) == 1 {
					close(entered)
					<-release
				}
				return ok(""), nil
			default:
				return pkgmgr.Result{ExitCode: 127}, nil
			}
		}}

		doneA := make(chan error, 1)
		go func() {
			_, err := ts.Configure(context.Background(), []string{"first.example.com"})
			doneA <- err
		}()
		<-entered

		ctxB, cancelB := context.WithCancel(context.Background())
		doneB := make(chan error, 1)
		go func() {
			_, err := ts.Configure(ctxB, []string{"second.example.com"})
			doneB <- err
		}()
		time.Sleep(15 * time.Millisecond)
		cancelB()
		close(release)

		if err := <-doneA; err != nil {
			t.Fatalf("first configure failed: %v", err)
		}
		if err := <-doneB; !errors.Is(err, context.Canceled) {
			t.Fatalf("second configure err = %v, want context.Canceled", err)
		}
		if restarts.Load() != 1 {
			t.Fatalf("expected 1 restart, got %d", restarts.Load())
		}
		if got := readFile(t, root, "/etc/chrony.d/zenitdeck.conf"); !strings.Contains(got, "first.example.com") {
			t.Fatalf("drop-in overwritten by canceled waiter: %s", got)
		}
	})
}

func TestParseTimesyncOffsetEdgeCases(t *testing.T) {
	valid := []struct {
		name string
		in   string
		want float64
	}{
		{"negative ms", "Offset: -1.264ms", 0.001264},
		{"positive us", "Offset: +250us", -0.00025},
		{"micro sign", "Offset: +250µs", -0.00025},
		{"greek mu", "Offset: -250μs", 0.00025},
		{"zero bare", "Offset: 0", 0},
		{"zero plus", "Offset: +0", 0},
		{"zero minus", "Offset: -0", 0},
		{"zero minus ms", "Offset: -0ms", 0},
		{"zero seconds", "Offset: 0.0s", 0},
		{"compound neg", "Offset: -1min 23.456s", 83.456},
		{"compound full", "Offset: 2h 3min 4s 5ms 6us 7ns", -(2*3600 + 3*60 + 4 + 0.005 + 0.000006 + 7e-9)},
		{"compound year month day", "Offset: 1y 2month 3d", -(31557600 + 2*2629800 + 3*86400)},
		{"compound week day", "Offset: -1w 2d", 9 * 86400},
		{"go duration", "Offset: 1m30s", -90},
		{"go compound", "Offset: 1h2m3s", -3723},
		{"sec unit", "Offset: 1.5sec", -1.5},
		{"comma decimal and nbsp", "  Offset\t:\t-1,264\u00a0ms  \r\n", 0.001264},
		{"space around colon and sign", "Offset : - 1,264 ms", 0.001264},
		{"tab in compound", "Offset: -1min\t2,5s", 62.5},
		{"space before unit", "Offset: 1.5 s", -1.5},
		{"realistic dead RTC", "Offset: -500000h", 500000 * 3600},
		{"underflows cleanly to zero", "Offset: 0." + strings.Repeat("0", 400) + "1s", 0},
	}
	for _, tt := range valid {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ParseTimesyncOffset(tt.in)
			if !ok {
				t.Fatalf("ParseTimesyncOffset(%q) failed", tt.in)
			}
			if math.IsNaN(got) || math.IsInf(got, 0) {
				t.Fatalf("non-finite offset %v for %q", got, tt.in)
			}
			if got == 0 && math.Signbit(got) {
				t.Fatalf("negative zero returned for %q", tt.in)
			}
			if !approx(got, tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}

	invalid := []string{
		"",
		"Off",
		"Offset",
		"Offset:",
		"Offset:   ",
		"Offset: -",
		"Offset: +",
		"Offset: - ",
		"Offset: --1ms",
		"Offset: +-1ms",
		"Offset: 1s -2ms",
		"Offset: NaN",
		"Offset: Inf",
		"Offset: -Inf",
		"Offset: +Infms",
		"Offset: NaNs",
		"Offset: 999999999h",
		"Offset: 300y",
		"Offset: 1e309s",
		"Offset: 1e20s",
		"Offset: " + strings.Repeat("9", 400) + "s",
		"Offset: -1.",
		"Offset: -1.264",
		"Offset: 10",
		"Offset: 1,ms",
		"Offset: ,5ms",
		"Offset: 1,234.5ms",
		"Offset: 1,2,3ms",
		"Offset: 1.264ms bogus",
		"Offset: bogus",
		"Delay: 30ms",
		"Offset: bogus\nOffset: 1ms\n",
	}
	for _, in := range invalid {
		if off, ok := ParseTimesyncOffset(in); ok {
			t.Errorf("ParseTimesyncOffset(%q) unexpectedly returned (%v, true)", in, off)
		}
	}
}

func TestParseChronyEdgeCases(t *testing.T) {
	tr, err := ParseChronyTracking("C0000201, 192.0.2.1, 3, 1, -0.5, 0, 0, 0, 0, 0, 0, 0, 64, Normal\r\n")
	if err != nil || !tr.Synchronized || !approx(tr.OffsetSeconds, 0.5) {
		t.Fatalf("unexpected tracking: %+v err=%v", tr, err)
	}
	tr, err = ParseChronyTracking("C0000201,192.0.2.1,3,1,0.0,0,0,0,0,0,0,0,64,Normal\r\n")
	if err != nil || tr.OffsetSeconds != 0 || math.Signbit(tr.OffsetSeconds) {
		t.Fatalf("zero offset normalization failed: %+v err=%v", tr, err)
	}
	tr, err = ParseChronyTracking("C0000201,192.0.2.1,3,1,0.0,0,0,0,0,0,0,0,64,Not synchronized\r\n")
	if err != nil || tr.Synchronized {
		t.Fatalf("US spelling unsync failed: %+v err=%v", tr, err)
	}
	tr, err = ParseChronyTracking("7f7f0101,192.0.2.1,3,1,0.0,0,0,0,0,0,0,0,64,Normal\n")
	if err != nil || tr.Synchronized {
		t.Fatalf("local refID unsync failed: %+v err=%v", tr, err)
	}
	tr, err = ParseChronyTracking("C0000201,192.0.2.1,3,1,-1e8,0,0,0,0,0,0,0,64,Normal\n")
	if err != nil || !approx(tr.OffsetSeconds, 1e8) {
		t.Fatalf("large valid offset failed: %+v err=%v", tr, err)
	}

	bad := []string{
		"",
		"a,b,c",
		",192.0.2.1,3,1,0.001,0,0,0,0,0,0,0,64,Normal",
		"C0000201,192.0.2.1,3,1,0.001,0,0,0,0,0,0,0,64,",
		"C0000201,192.0.2.1,3,1,NaN,0,0,0,0,0,0,0,64,Normal",
		"C0000201,192.0.2.1,3,1,Inf,0,0,0,0,0,0,0,64,Normal",
		"C0000201,192.0.2.1,3,1,-Inf,0,0,0,0,0,0,0,64,Normal",
		"C0000201,192.0.2.1,3,1,+Inf,0,0,0,0,0,0,0,64,Normal",
		"C0000201,192.0.2.1,3,1,1e20,0,0,0,0,0,0,0,64,Normal",
		"C0000201,192.0.2.1,3,1,1e309,0,0,0,0,0,0,0,64,Normal",
		"C0000201,192.0.2.1,3,1,1_0.5,0,0,0,0,0,0,0,64,Normal",
		"C0000201,192.0.2.1,3,1,0x1p2,0,0,0,0,0,0,0,64,Normal",
	}
	for _, in := range bad {
		if got, err := ParseChronyTracking(in); err == nil {
			t.Errorf("ParseChronyTracking(%q) unexpectedly succeeded: %+v", in, got)
		}
	}
	if _, err := ParseChronyTracking(strings.Repeat("x", 1000)); err == nil || len(err.Error()) > 400 {
		t.Fatalf("expected truncated error message, got %v", err)
	}
	if got := ParseChronySources(" ^ , * , 192.0.2.1 \r\n = , + , 192.0.2.2 \r\n"); !reflect.DeepEqual(got, []string{"192.0.2.1", "192.0.2.2"}) {
		t.Fatalf("ParseChronySources spacing failed: %v", got)
	}
}

func TestParseNTPQEdgeCases(t *testing.T) {
	// Non-finite, extreme, and Go-specific numeric literals must not corrupt offset.
	for _, bad := range []string{"NaN", "Inf", "-Inf", "1e20", "1_0", "0x1p2"} {
		line := "*192.0.2.21      .GPS.            1 u   33   64  377    0.512   " + bad + "   0.045\n"
		synced, off, servers := ParseNTPQ(line)
		if !synced || off != 0 || !reflect.DeepEqual(servers, []string{"192.0.2.21"}) {
			t.Errorf("bad offset %q: synced=%v off=%v servers=%v", bad, synced, off, servers)
		}
	}
	// Prior valid offset is preserved if a later peer carries an invalid offset.
	synced, off, _ := ParseNTPQ(
		"*192.0.2.21 .GPS. 1 u 33 64 377 0.512 -2.500 0.045\n" +
			"*192.0.2.22 .GPS. 1 u 33 64 377 0.512 NaN 0.045\n",
	)
	if !synced || !approx(off, 0.0025) {
		t.Fatalf("valid offset overwritten: synced=%v off=%v", synced, off)
	}
	// Zero offset must not be -0.0.
	_, off, _ = ParseNTPQ("*192.0.2.21 .GPS. 1 u 33 64 377 0.512 +0.000 0.045\n")
	if off != 0 || math.Signbit(off) {
		t.Fatalf("expected +0.0, got %v (signbit=%v)", off, math.Signbit(off))
	}
	// Large realistic negative offset.
	_, off, _ = ParseNTPQ("*192.0.2.21 .GPS. 1 u 33 64 377 0.512 -500000000000.0 0.045\n")
	if !approx(off, 5e8) {
		t.Fatalf("expected 5e8, got %v", off)
	}
	// Unexpected indentation, localized decimal comma, CRLF, missing jitter column.
	synced, off, servers := ParseNTPQ("  *192.0.2.21 .GPS. 1 u 33 64 377 0,512 -2,500\r\n")
	if !synced || !approx(off, 0.0025) || !reflect.DeepEqual(servers, []string{"192.0.2.21"}) {
		t.Fatalf("indented comma line: synced=%v off=%v servers=%v", synced, off, servers)
	}
	synced, off, servers = ParseNTPQ("\u00a0*192.0.2.21 .GPS. 1 u 33 64 377 0.512 -1.000 0.01\r\n")
	if !synced || !approx(off, 0.001) || !reflect.DeepEqual(servers, []string{"192.0.2.21"}) {
		t.Fatalf("nbsp line: synced=%v off=%v servers=%v", synced, off, servers)
	}
	// Indented hostname starting with 'o' or 'x' must not be misread as PPS/falseticker tally.
	synced, off, servers = ParseNTPQ(" one.example.com .GPS. 1 u 33 64 377 0.512 -2.500 0.045\n")
	if synced || off != 0 || !reflect.DeepEqual(servers, []string{"one.example.com"}) {
		t.Fatalf("hostname starting with o misread: synced=%v off=%v servers=%v", synced, off, servers)
	}
	// Truncated / informational lines are ignored.
	synced, off, servers = ParseNTPQ("  ===\nNo association ID's returned\n*192.0.2.21 .GPS. 1 u 33 64 377 0.512\n")
	if synced || off != 0 || len(servers) != 0 {
		t.Fatalf("truncated output parsed: synced=%v off=%v servers=%v", synced, off, servers)
	}
}

func TestBoundedCommandOutput(t *testing.T) {
	t.Run("limitedBuffer caps and is race safe", func(t *testing.T) {
		lb := &limitedBuffer{max: 100}
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				payload := []byte(strings.Repeat("a", 64))
				n, err := lb.Write(payload)
				if err != nil || n != len(payload) {
					t.Errorf("Write returned (%d, %v)", n, err)
				}
			}()
		}
		wg.Wait()
		if got := lb.String(); len(got) != 100 {
			t.Fatalf("len=%d, want 100", len(got))
		}
		if !lb.truncated {
			t.Fatal("expected truncated=true")
		}
	})

	t.Run("custom runner output is bounded", func(t *testing.T) {
		ts, _ := newTS(t, newFake(), []string{"chronyc"}, nil)
		ts.Sys.Runner = hookRunner{fn: func(_ context.Context, _ pkgmgr.Command) (pkgmgr.Result, error) {
			return pkgmgr.Result{
				Stdout: strings.Repeat("O", maxCommandStdout*2),
				Stderr: strings.Repeat("E", maxCommandStderr*2),
			}, nil
		}}
		res, ok, err := ts.run(context.Background(), "chronyc", "-c", "tracking")
		if err != nil || !ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
		if len(res.Stdout) != maxCommandStdout {
			t.Fatalf("stdout len=%d, want %d", len(res.Stdout), maxCommandStdout)
		}
		if len(res.Stderr) != maxCommandStderr {
			t.Fatalf("stderr len=%d, want %d", len(res.Stderr), maxCommandStderr)
		}
	})

	t.Run("runBoundedExec caps ExecRunner stdout and stderr", func(t *testing.T) {
		root := t.TempDir()
		script := filepath.Join(root, "usr/bin/chronyc")
		if err := os.MkdirAll(filepath.Dir(script), 0o755); err != nil {
			t.Fatal(err)
		}
		// Write ~512 KiB to stdout and ~128 KiB to stderr (exceeds both caps).
		body := "#!/bin/sh\n" +
			"chunk=$(printf '%01024d' 0)\n" +
			"i=0\n" +
			"while [ $i -lt 512 ]; do printf '%s' \"$chunk\"; i=$((i+1)); done\n" +
			"i=0\n" +
			"while [ $i -lt 128 ]; do printf '%s' \"$chunk\" >&2; i=$((i+1)); done\n" +
			"exit 7\n"
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		ts, err := New(&pkgmgr.System{Root: root, Runner: pkgmgr.ExecRunner{}}, DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		res, ok, err := ts.run(context.Background(), "chronyc", "-c", "tracking")
		if err != nil || !ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
		if res.ExitCode != 7 {
			t.Fatalf("exit=%d, want 7", res.ExitCode)
		}
		if len(res.Stdout) != maxCommandStdout {
			t.Fatalf("stdout len=%d, want %d", len(res.Stdout), maxCommandStdout)
		}
		if len(res.Stderr) != maxCommandStderr {
			t.Fatalf("stderr len=%d, want %d", len(res.Stderr), maxCommandStderr)
		}
	})

	t.Run("runBoundedExec respects cancellation and absolute path", func(t *testing.T) {
		if _, err := runBoundedExec(context.Background(), "relative/cmd", nil, 64, 64); err == nil {
			t.Fatal("expected error for relative path")
		}
		dir := t.TempDir()
		script := filepath.Join(dir, "sleep.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err := runBoundedExec(ctx, script, nil, 64, 64)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err=%v, want context.DeadlineExceeded", err)
		}
	})
}
