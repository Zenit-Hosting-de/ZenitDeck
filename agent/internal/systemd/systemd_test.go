package systemd

import (
	"context"
	"errors"
	"math"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coreos/go-systemd/v22/dbus"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type fakeBus struct {
	mu        sync.Mutex
	units     []dbus.UnitStatus
	files     []dbus.UnitFile
	props     map[string]map[string]any
	typeProps map[string]map[string]any
	jobResult string // "" = never completes
	jobErr    error
	propsErr  map[string]error
	calls     []string
	closed    bool
}

func (f *fakeBus) record(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
}

func (f *fakeBus) Connected() bool { return !f.closed }
func (f *fakeBus) Close()          { f.closed = true }

func (f *fakeBus) ListUnitsByPatternsContext(_ context.Context, states, patterns []string) ([]dbus.UnitStatus, error) {
	f.record("list " + strings.Join(states, ",") + " " + strings.Join(patterns, ","))
	var out []dbus.UnitStatus
	for _, u := range f.units {
		match := false
		for _, p := range patterns {
			if ok, _ := path.Match(p, u.Name); ok {
				match = true
			}
		}
		if !match {
			continue
		}
		if len(states) > 0 {
			ok := false
			for _, s := range states {
				if s == u.ActiveState || s == u.SubState || s == u.LoadState {
					ok = true
				}
			}
			if !ok {
				continue
			}
		}
		out = append(out, u)
	}
	return out, nil
}

func (f *fakeBus) ListUnitFilesByPatternsContext(context.Context, []string, []string) ([]dbus.UnitFile, error) {
	return f.files, nil
}

func (f *fakeBus) GetUnitPropertiesContext(_ context.Context, unit string) (map[string]any, error) {
	if err := f.propsErr[unit]; err != nil {
		return nil, err
	}
	p, ok := f.props[unit]
	if !ok {
		return map[string]any{"Id": unit, "LoadState": "not-found", "ActiveState": "inactive", "SubState": "dead"}, nil
	}
	return p, nil
}

func (f *fakeBus) GetUnitTypePropertiesContext(_ context.Context, unit, typ string) (map[string]any, error) {
	f.record("typeprops " + unit + " " + typ)
	return f.typeProps[unit], nil
}

func (f *fakeBus) job(name, op string, ch chan<- string) (int, error) {
	f.record(op + " " + name)
	if f.jobErr != nil {
		return 0, f.jobErr
	}
	if f.jobResult != "" {
		ch <- f.jobResult
	}
	return 1, nil
}

func (f *fakeBus) StartUnitContext(_ context.Context, n, mode string, ch chan<- string) (int, error) {
	return f.job(n, "start/"+mode, ch)
}
func (f *fakeBus) StopUnitContext(_ context.Context, n, mode string, ch chan<- string) (int, error) {
	return f.job(n, "stop/"+mode, ch)
}
func (f *fakeBus) RestartUnitContext(_ context.Context, n, mode string, ch chan<- string) (int, error) {
	return f.job(n, "restart/"+mode, ch)
}
func (f *fakeBus) ReloadUnitContext(_ context.Context, n, mode string, ch chan<- string) (int, error) {
	return f.job(n, "reload/"+mode, ch)
}
func (f *fakeBus) EnableUnitFilesContext(_ context.Context, files []string, runtime, force bool) (bool, []dbus.EnableUnitFileChange, error) {
	f.record("enable " + strings.Join(files, ","))
	return true, nil, nil
}
func (f *fakeBus) DisableUnitFilesContext(_ context.Context, files []string, runtime bool) ([]dbus.DisableUnitFileChange, error) {
	f.record("disable " + strings.Join(files, ","))
	return nil, nil
}
func (f *fakeBus) ReloadContext(context.Context) error {
	f.record("daemon-reload")
	return nil
}

func newFake() *fakeBus {
	return &fakeBus{
		units: []dbus.UnitStatus{
			{Name: "nginx.service", Description: "nginx", LoadState: "loaded", ActiveState: "active", SubState: "running"},
			{Name: "cron.service", Description: "cron", LoadState: "loaded", ActiveState: "failed", SubState: "failed"},
			{Name: "dev-sda1.device", LoadState: "loaded", ActiveState: "active", SubState: "plugged"},
			{Name: "logrotate.timer", LoadState: "loaded", ActiveState: "active", SubState: "waiting"},
		},
		files: []dbus.UnitFile{
			{Path: "/lib/systemd/system/nginx.service", Type: "enabled"},
			{Path: "/lib/systemd/system/cron.service", Type: "disabled"},
		},
		props: map[string]map[string]any{
			"nginx.service": {
				"Id": "nginx.service", "Description": "nginx", "LoadState": "loaded", "ActiveState": "active",
				"SubState": "running", "UnitFileState": "enabled", "StateChangeTimestamp": uint64(1_700_000_000_000_000),
			},
			"logrotate.timer": {"Id": "logrotate.timer", "LoadState": "loaded", "ActiveState": "active", "SubState": "waiting"},
		},
		typeProps: map[string]map[string]any{
			"nginx.service": {"MainPID": uint32(1234), "NRestarts": uint32(2), "MemoryCurrent": uint64(4096), "CPUUsageNSec": uint64(math.MaxUint64)},
		},
		jobResult: "done",
	}
}

func newManager(t *testing.T, bus *fakeBus, cfg Config) *Manager {
	t.Helper()
	m, err := New(cfg, func(context.Context) (Bus, error) { return bus, nil })
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestValidateUnitName(t *testing.T) {
	tests := []struct {
		name string
		ok   bool
	}{
		{"nginx.service", true},
		{"getty@tty1.service", true},
		{"foo@.service", true},
		{"systemd-fsck@dev-disk-by\\x2duuid-1234.service", true},
		{"srv-data.mount", true},
		{"multi-user.target", true},
		{"a:b_c.socket", true},
		{"backup.timer", true},
		{"x.path", true},
		{"", false},
		{"nginx", false},
		{"dev-sda.device", false},
		{"-rf.service", false},
		{".hidden.service", false},
		{"a b.service", false},
		{"a;b.service", false},
		{"a/b.service", false},
		{"a@b@c.service", false},
		{"ngïnx.service", false},
		{"a\n.service", false},
		{strings.Repeat("a", 250) + ".service", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateUnitName(tt.name); (err == nil) != tt.ok {
				t.Fatalf("ValidateUnitName(%q) = %v, want ok=%v", tt.name, err, tt.ok)
			}
		})
	}
}

func TestValidatePatternsStates(t *testing.T) {
	tests := []struct {
		name     string
		patterns []string
		states   []string
		ok       bool
	}{
		{"empty", nil, nil, true},
		{"globs", []string{"nginx*", "*.service", "getty@*.service", "[ab]*.timer"}, []string{"active", "not-found"}, true},
		{"option-like", []string{"--all"}, nil, false},
		{"space", []string{"a b"}, nil, false},
		{"bad glob", []string{"[a"}, nil, false},
		{"empty pattern", []string{""}, nil, false},
		{"too many", make([]string, MaxPatterns+1), nil, false},
		{"bad state", nil, []string{"Active"}, false},
		{"state injection", nil, []string{"active;rm"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := errors.Join(ValidatePatterns(tt.patterns), ValidateStates(tt.states))
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v, want ok=%v", err, tt.ok)
			}
		})
	}
}

func TestListUnits(t *testing.T) {
	tests := []struct {
		name     string
		patterns []string
		states   []string
		want     []string
	}{
		{"all allowed types", nil, nil, []string{"cron.service", "logrotate.timer", "nginx.service"}},
		{"pattern", []string{"ng*"}, nil, []string{"nginx.service"}},
		{"device filtered by suffix", []string{"dev-*"}, nil, nil},
		{"state", nil, []string{"failed"}, []string{"cron.service"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newManager(t, newFake(), Config{})
			got, err := m.ListUnits(context.Background(), tt.patterns, tt.states)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, u := range got {
				names = append(names, u.GetName())
			}
			if strings.Join(names, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("units = %v, want %v", names, tt.want)
			}
			for _, u := range got {
				if u.GetName() == "nginx.service" && u.GetUnitFileState() != "enabled" {
					t.Fatalf("unit file state %q", u.GetUnitFileState())
				}
			}
		})
	}
}

func TestUnitStatus(t *testing.T) {
	m := newManager(t, newFake(), Config{})
	tests := []struct {
		name  string
		unit  string
		check func(t *testing.T, u *agentv1.Unit)
		err   bool
	}{
		{"service with accounting", "nginx.service", func(t *testing.T, u *agentv1.Unit) {
			if u.GetMainPid() != 1234 || u.GetRestarts() != 2 || u.GetMemoryBytes() != 4096 {
				t.Fatalf("unit %v", u)
			}
			if u.CpuNsec != nil {
				t.Fatal("cpu_nsec must be unset for (uint64)-1")
			}
			if !u.GetSince().AsTime().Equal(time.UnixMicro(1_700_000_000_000_000)) {
				t.Fatalf("since %v", u.GetSince().AsTime())
			}
		}, false},
		{"timer without type props", "logrotate.timer", func(t *testing.T, u *agentv1.Unit) {
			if u.MemoryBytes != nil || u.GetSubState() != "waiting" {
				t.Fatalf("unit %v", u)
			}
		}, false},
		{"not found", "missing.service", func(t *testing.T, u *agentv1.Unit) {
			if u.GetLoadState() != "not-found" {
				t.Fatalf("unit %v", u)
			}
		}, false},
		{"invalid", "../x.service", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, err := m.UnitStatus(context.Background(), tt.unit)
			if (err != nil) != tt.err {
				t.Fatalf("err = %v", err)
			}
			if tt.check != nil {
				tt.check(t, u)
			}
		})
	}
}

func TestControlUnit(t *testing.T) {
	tests := []struct {
		name      string
		unit      string
		op        agentv1.UnitOperation
		cfg       Config
		bus       func(*fakeBus)
		wantCalls []string
		wantErr   error
		anyErr    bool
	}{
		{name: "start", unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_START, wantCalls: []string{"start/replace nginx.service"}},
		{name: "stop", unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_STOP, wantCalls: []string{"stop/replace nginx.service"}},
		{name: "restart", unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_RESTART, wantCalls: []string{"restart/replace nginx.service"}},
		{name: "reload", unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_RELOAD, wantCalls: []string{"reload/replace nginx.service"}},
		{name: "enable", unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_ENABLE, wantCalls: []string{"enable nginx.service", "daemon-reload"}},
		{name: "disable", unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_DISABLE, wantCalls: []string{"disable nginx.service", "daemon-reload"}},
		{name: "stop agent refused", unit: AgentUnit, op: agentv1.UnitOperation_UNIT_OPERATION_STOP, wantErr: ErrProtected},
		{name: "restart agent refused", unit: AgentUnit, op: agentv1.UnitOperation_UNIT_OPERATION_RESTART, wantErr: ErrProtected},
		{name: "disable agent refused", unit: AgentUnit, op: agentv1.UnitOperation_UNIT_OPERATION_DISABLE, wantErr: ErrProtected},
		{name: "reload agent allowed", unit: AgentUnit, op: agentv1.UnitOperation_UNIT_OPERATION_RELOAD, wantCalls: []string{"reload/replace " + AgentUnit}},
		{name: "configured protected", unit: "sshd.service", op: agentv1.UnitOperation_UNIT_OPERATION_STOP,
			cfg: Config{ProtectedUnits: []string{"sshd.service"}}, wantErr: ErrProtected},
		{name: "protection disabled explicitly", unit: AgentUnit, op: agentv1.UnitOperation_UNIT_OPERATION_STOP,
			cfg: Config{ProtectedUnits: []string{}}, wantCalls: []string{"stop/replace " + AgentUnit}},
		{name: "job failed", unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_START,
			bus: func(b *fakeBus) { b.jobResult = "failed" }, wantErr: ErrJobFailed},
		{name: "job timeout", unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_START,
			cfg: Config{JobTimeoutSeconds: 1}, bus: func(b *fakeBus) { b.jobResult = "" }, wantErr: ErrJobFailed},
		{name: "bus error", unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_START,
			bus: func(b *fakeBus) { b.jobErr = errors.New("access denied") }, anyErr: true},
		{name: "unspecified op", unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_UNSPECIFIED, anyErr: true},
		{name: "invalid unit", unit: "nginx", op: agentv1.UnitOperation_UNIT_OPERATION_START, anyErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bus := newFake()
			if tt.bus != nil {
				tt.bus(bus)
			}
			m := newManager(t, bus, tt.cfg)
			u, err := m.ControlUnit(context.Background(), tt.unit, tt.op)
			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			case tt.anyErr:
				if err == nil {
					t.Fatal("expected error")
				}
				return
			case err != nil:
				t.Fatal(err)
			}
			if u.GetName() != tt.unit {
				t.Fatalf("status %v", u)
			}
			var got []string
			for _, c := range bus.calls {
				if !strings.HasPrefix(c, "typeprops") {
					got = append(got, c)
				}
			}
			if strings.Join(got, "|") != strings.Join(tt.wantCalls, "|") {
				t.Fatalf("calls = %v, want %v", got, tt.wantCalls)
			}
		})
	}
}

// sshAlias registers ssh.service with its Debian alias sshd.service.
func sshAlias(b *fakeBus) {
	ssh := map[string]any{"Id": "ssh.service", "Names": []string{"ssh.service", "sshd.service"},
		"LoadState": "loaded", "ActiveState": "active", "SubState": "running"}
	b.props["ssh.service"] = ssh
	b.props["sshd.service"] = ssh
}

func TestControlUnitProtectedAliases(t *testing.T) {
	stop := agentv1.UnitOperation_UNIT_OPERATION_STOP
	tests := []struct {
		name      string
		unit      string
		op        agentv1.UnitOperation
		protected []string
		bus       func(*fakeBus)
		wantErr   error
		wantCall  string
	}{
		{name: "direct name", unit: "ssh.service", op: stop, protected: []string{"ssh.service"}, bus: sshAlias, wantErr: ErrProtected},
		{name: "alias of protected unit", unit: "sshd.service", op: stop, protected: []string{"ssh.service"}, bus: sshAlias, wantErr: ErrProtected},
		{name: "canonical name of protected alias", unit: "ssh.service", op: agentv1.UnitOperation_UNIT_OPERATION_RESTART,
			protected: []string{"sshd.service"}, bus: sshAlias, wantErr: ErrProtected},
		{name: "disable alias refused", unit: "sshd.service", op: agentv1.UnitOperation_UNIT_OPERATION_DISABLE,
			protected: []string{"ssh.service"}, bus: sshAlias, wantErr: ErrProtected},
		{name: "unrelated unit", unit: "nginx.service", op: stop, protected: []string{"ssh.service"}, bus: sshAlias,
			wantCall: "stop/replace nginx.service"},
		{name: "start of alias allowed", unit: "sshd.service", op: agentv1.UnitOperation_UNIT_OPERATION_START,
			protected: []string{"ssh.service"}, bus: sshAlias, wantCall: "start/replace sshd.service"},
		{name: "resolution error refused", unit: "nginx.service", op: stop, protected: []string{"ssh.service"},
			bus: func(b *fakeBus) { b.propsErr = map[string]error{"nginx.service": errors.New("dbus timeout")} }, wantErr: ErrUnresolved},
		{name: "service resolution failure fails closed with no protected units", unit: "nginx.service", op: stop, protected: []string{},
			bus: func(b *fakeBus) { b.propsErr = map[string]error{"nginx.service": errors.New("dbus timeout")} }, wantErr: ErrUnresolved},
		{name: "no protected units skips non-target non-service resolution", unit: "logrotate.timer", op: stop, protected: []string{},
			bus: func(b *fakeBus) { b.propsErr = map[string]error{"logrotate.timer": errors.New("dbus timeout")} }, wantErr: nil, wantCall: "stop/replace logrotate.timer"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bus := newFake()
			tt.bus(bus)
			m := newManager(t, bus, Config{ProtectedUnits: tt.protected})
			_, err := m.ControlUnit(context.Background(), tt.unit, tt.op)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				for _, c := range bus.calls {
					if !strings.HasPrefix(c, "typeprops") {
						t.Fatalf("operation executed despite refusal: %v", bus.calls)
					}
				}
				return
			}
			if tt.wantCall == "" {
				t.Fatal("test case needs wantErr or wantCall")
			}
			// A status read after the operation may fail in the fake (props
			// error); only the executed job matters here.
			if !slices.Contains(bus.calls, tt.wantCall) {
				t.Fatalf("calls = %v, want %q (err %v)", bus.calls, tt.wantCall, err)
			}
		})
	}
}

func TestProtectedFlag(t *testing.T) {
	tests := []struct {
		name      string
		protected []string
		unit      string
		want      bool
	}{
		{name: "agent unit by default", protected: nil, unit: AgentUnit, want: true},
		{name: "plain unit", protected: nil, unit: "nginx.service", want: false},
		{name: "alias resolved in status", protected: []string{"sshd.service"}, unit: "ssh.service", want: true},
		{name: "protection disabled", protected: []string{}, unit: AgentUnit, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bus := newFake()
			sshAlias(bus)
			bus.units = append(bus.units, dbus.UnitStatus{Name: AgentUnit, LoadState: "loaded", ActiveState: "active", SubState: "running"})
			m := newManager(t, bus, Config{ProtectedUnits: tt.protected})
			u, err := m.UnitStatus(context.Background(), tt.unit)
			if err != nil {
				t.Fatal(err)
			}
			if u.GetProtected() != tt.want {
				t.Fatalf("UnitStatus protected = %v, want %v", u.GetProtected(), tt.want)
			}
			if tt.unit == "ssh.service" {
				return // not part of the listed units
			}
			list, err := m.ListUnits(context.Background(), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, lu := range list {
				if lu.GetName() == tt.unit && lu.GetProtected() != tt.want {
					t.Fatalf("ListUnits protected = %v, want %v", lu.GetProtected(), tt.want)
				}
			}
		})
	}
}

func TestReconnect(t *testing.T) {
	dials := 0
	m, err := New(Config{}, func(context.Context) (Bus, error) {
		dials++
		return newFake(), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := m.ListUnits(ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ListUnits(ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	m.bus.(*fakeBus).closed = true
	if _, err := m.ListUnits(ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	if dials != 2 {
		t.Fatalf("dials = %d", dials)
	}
	m.Close()
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		ok   bool
	}{
		{"defaults", Config{}, true},
		{"bad unit", Config{ProtectedUnits: []string{"x"}}, false},
		{"timeout", Config{JobTimeoutSeconds: 1000}, false},
		{"poll", Config{FailedPollSeconds: -1}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.cfg.WithDefaults().Validate(); (err == nil) != tt.ok {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestWatchFailed(t *testing.T) {
	bus := newFake()
	m := newManager(t, bus, Config{FailedPollSeconds: 1})
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan UnitEvent, 4)
	done := make(chan struct{})
	go func() {
		m.WatchFailed(ctx, func(_ context.Context, ev UnitEvent) bool { got <- ev; return true })
		close(done)
	}()
	select {
	case ev := <-got:
		if ev.Kind != UnitFailed || ev.Unit != "cron.service" || ev.SubState != "failed" {
			t.Fatalf("event %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no event")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("WatchFailed did not return")
	}
}

// pollStep is one poll of TestPollFailed: the units failed at that moment,
// whether the panel accepts events, and the events expected to be reported.
type pollStep struct {
	failed  []string
	deliver bool
	want    []string // "kind unit"
}

func TestPollFailed(t *testing.T) {
	tests := []struct {
		name  string
		steps []pollStep
	}{
		{name: "already failed at start is reported once", steps: []pollStep{
			{failed: []string{"cron.service"}, deliver: true, want: []string{"unit_failed cron.service"}},
			{failed: []string{"cron.service"}, deliver: true},
		}},
		{name: "fail recover fail again", steps: []pollStep{
			{deliver: true},
			{failed: []string{"nginx.service"}, deliver: true, want: []string{"unit_failed nginx.service"}},
			{deliver: true, want: []string{"unit_recovered nginx.service"}},
			{deliver: true},
			{failed: []string{"nginx.service"}, deliver: true, want: []string{"unit_failed nginx.service"}},
		}},
		{name: "undelivered failure is sent again", steps: []pollStep{
			{failed: []string{"nginx.service"}, deliver: false, want: []string{"unit_failed nginx.service"}},
			{failed: []string{"nginx.service"}, deliver: false, want: []string{"unit_failed nginx.service"}},
			{failed: []string{"nginx.service"}, deliver: true, want: []string{"unit_failed nginx.service"}},
			{failed: []string{"nginx.service"}, deliver: true},
		}},
		{name: "undelivered recovery is sent again", steps: []pollStep{
			{failed: []string{"nginx.service"}, deliver: true, want: []string{"unit_failed nginx.service"}},
			{deliver: false, want: []string{"unit_recovered nginx.service"}},
			{deliver: true, want: []string{"unit_recovered nginx.service"}},
			{deliver: true},
		}},
		{name: "recovery before the failure was delivered is not reported", steps: []pollStep{
			{failed: []string{"nginx.service"}, deliver: false, want: []string{"unit_failed nginx.service"}},
			{deliver: true},
		}},
		{name: "several units", steps: []pollStep{
			{failed: []string{"cron.service", "nginx.service"}, deliver: true, want: []string{"unit_failed cron.service", "unit_failed nginx.service"}},
			{failed: []string{"nginx.service"}, deliver: true, want: []string{"unit_recovered cron.service"}},
			{deliver: true, want: []string{"unit_recovered nginx.service"}},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bus := newFake()
			m := newManager(t, bus, Config{FailedPollSeconds: 1})
			tr := newFailedTracker()
			for i, step := range tt.steps {
				failed := map[string]bool{}
				for _, u := range step.failed {
					failed[u] = true
				}
				for j := range bus.units {
					u := &bus.units[j]
					if !strings.HasSuffix(u.Name, ".service") {
						continue
					}
					if failed[u.Name] {
						u.ActiveState, u.SubState = "failed", "failed"
					} else {
						u.ActiveState, u.SubState = "active", "running"
					}
				}
				var got []string
				err := m.pollFailed(context.Background(), tr, func(_ context.Context, ev UnitEvent) bool {
					got = append(got, string(ev.Kind)+" "+ev.Unit)
					return step.deliver
				})
				if err != nil {
					t.Fatalf("step %d: %v", i, err)
				}
				sort.Strings(got)
				if strings.Join(got, "|") != strings.Join(step.want, "|") {
					t.Fatalf("step %d: events %v, want %v", i, got, step.want)
				}
			}
		})
	}
}

func TestBlockedTargets(t *testing.T) {
	targets := []string{
		"poweroff.target",
		"halt.target",
		"reboot.target",
		"kexec.target",
		"rescue.target",
		"emergency.target",
		"ctrl-alt-del.target",
		"shutdown.target",
		"exit.target",
		"suspend.target",
		"hibernate.target",
		"hybrid-sleep.target",
		"suspend-then-hibernate.target",
		"sleep.target",
		"systemd-poweroff.service",
		"systemd-halt.service",
		"systemd-reboot.service",
		"systemd-kexec.service",
		"systemd-soft-reboot.service",
		"systemd-suspend.service",
		"systemd-hibernate.service",
		"systemd-hybrid-sleep.service",
		"systemd-suspend-then-hibernate.service",
		"rescue.service",
		"emergency.service",
	}
	ops := []agentv1.UnitOperation{
		agentv1.UnitOperation_UNIT_OPERATION_START,
		agentv1.UnitOperation_UNIT_OPERATION_STOP,
		agentv1.UnitOperation_UNIT_OPERATION_RESTART,
		agentv1.UnitOperation_UNIT_OPERATION_RELOAD,
		agentv1.UnitOperation_UNIT_OPERATION_ENABLE,
		agentv1.UnitOperation_UNIT_OPERATION_DISABLE,
	}
	for _, target := range targets {
		if !IsBlockedTarget(target) {
			t.Errorf("IsBlockedTarget(%q) = false, want true", target)
		}
		if !IsBlockedTarget(strings.ToUpper(target)) {
			t.Errorf("IsBlockedTarget(%q) = false, want true", strings.ToUpper(target))
		}
		bare := strings.TrimSuffix(strings.TrimSuffix(target, ".target"), ".service")
		if !IsBlockedTarget(bare) {
			t.Errorf("IsBlockedTarget(%q) = false, want true", bare)
		}
	}
	for _, safe := range []string{"", "multi-user.target", "network.target", "timers.target", "nginx.service"} {
		if IsBlockedTarget(safe) {
			t.Errorf("IsBlockedTarget(%q) = true, want false", safe)
		}
	}

	// Blocked targets must be refused on every operation even when
	// protected_units is explicitly empty.
	bus := newFake()
	m := newManager(t, bus, Config{ProtectedUnits: []string{}})
	for _, target := range append(append([]string(nil), targets...), "PowerOff.target") {
		for _, op := range ops {
			if err := m.CheckOperation(target, op); !errors.Is(err, ErrProtected) {
				t.Errorf("CheckOperation(%q, %v) = %v, want ErrProtected", target, op, err)
			}
			if _, err := m.ControlUnit(context.Background(), target, op); !errors.Is(err, ErrProtected) {
				t.Errorf("ControlUnit(%q, %v) = %v, want ErrProtected", target, op, err)
			}
		}
	}
	// Uppercase suffix is already rejected by ValidateUnitName.
	for _, op := range ops {
		if err := m.CheckOperation("REBOOT.TARGET", op); err == nil {
			t.Errorf("CheckOperation(REBOOT.TARGET, %v) = nil, want error", op)
		}
		if _, err := m.ControlUnit(context.Background(), "REBOOT.TARGET", op); err == nil {
			t.Errorf("ControlUnit(REBOOT.TARGET, %v) = nil, want error", op)
		}
	}
	if len(bus.calls) != 0 {
		t.Fatalf("blocked targets triggered bus calls: %v", bus.calls)
	}
}

func TestControlUnitBlockedTargetAliases(t *testing.T) {
	ops := []agentv1.UnitOperation{
		agentv1.UnitOperation_UNIT_OPERATION_START,
		agentv1.UnitOperation_UNIT_OPERATION_STOP,
		agentv1.UnitOperation_UNIT_OPERATION_RESTART,
		agentv1.UnitOperation_UNIT_OPERATION_RELOAD,
		agentv1.UnitOperation_UNIT_OPERATION_ENABLE,
		agentv1.UnitOperation_UNIT_OPERATION_DISABLE,
	}
	t.Run("alias Id poweroff.target", func(t *testing.T) {
		for _, op := range ops {
			bus := newFake()
			bus.props["default.target"] = map[string]any{
				"Id": "poweroff.target", "Names": []string{"default.target", "poweroff.target"},
				"LoadState": "loaded", "ActiveState": "inactive", "SubState": "dead",
			}
			m := newManager(t, bus, Config{ProtectedUnits: []string{}})
			if _, err := m.ControlUnit(context.Background(), "default.target", op); !errors.Is(err, ErrProtected) {
				t.Errorf("op %v: err = %v, want ErrProtected", op, err)
			}
			if len(bus.calls) != 0 {
				t.Fatalf("op %v executed despite alias block: %v", op, bus.calls)
			}
		}
	})
	t.Run("alias in Names reboot.target", func(t *testing.T) {
		bus := newFake()
		bus.props["custom.target"] = map[string]any{
			"Id": "custom.target", "Names": []string{"custom.target", "REBOOT.TARGET"},
			"LoadState": "loaded", "ActiveState": "inactive", "SubState": "dead",
		}
		m := newManager(t, bus, Config{ProtectedUnits: []string{}})
		if _, err := m.ControlUnit(context.Background(), "custom.target", agentv1.UnitOperation_UNIT_OPERATION_START); !errors.Is(err, ErrProtected) {
			t.Fatalf("err = %v, want ErrProtected", err)
		}
	})
	t.Run("alias Id systemd-poweroff.service", func(t *testing.T) {
		for _, op := range ops {
			bus := newFake()
			bus.props["custom.service"] = map[string]any{
				"Id": "systemd-poweroff.service", "Names": []string{"custom.service", "systemd-poweroff.service"},
				"LoadState": "loaded", "ActiveState": "inactive", "SubState": "dead",
			}
			m := newManager(t, bus, Config{ProtectedUnits: []string{}})
			if _, err := m.ControlUnit(context.Background(), "custom.service", op); !errors.Is(err, ErrProtected) {
				t.Errorf("op %v: err = %v, want ErrProtected", op, err)
			}
			if len(bus.calls) != 0 {
				t.Fatalf("op %v executed despite service alias block: %v", op, bus.calls)
			}
		}
	})
	t.Run("alias in Names systemd-reboot.service", func(t *testing.T) {
		bus := newFake()
		bus.props["helper.service"] = map[string]any{
			"Id": "helper.service", "Names": []string{"helper.service", "SYSTEMD-REBOOT.SERVICE"},
			"LoadState": "loaded", "ActiveState": "inactive", "SubState": "dead",
		}
		m := newManager(t, bus, Config{ProtectedUnits: []string{}})
		if _, err := m.ControlUnit(context.Background(), "helper.service", agentv1.UnitOperation_UNIT_OPERATION_START); !errors.Is(err, ErrProtected) {
			t.Fatalf("err = %v, want ErrProtected", err)
		}
	})
	t.Run("target resolution failure fails closed", func(t *testing.T) {
		bus := newFake()
		bus.propsErr = map[string]error{"custom.target": errors.New("dbus timeout")}
		m := newManager(t, bus, Config{ProtectedUnits: []string{}})
		if _, err := m.ControlUnit(context.Background(), "custom.target", agentv1.UnitOperation_UNIT_OPERATION_START); !errors.Is(err, ErrUnresolved) {
			t.Fatalf("err = %v, want ErrUnresolved", err)
		}
	})
	t.Run("safe target allowed", func(t *testing.T) {
		bus := newFake()
		bus.props["multi-user.target"] = map[string]any{
			"Id": "multi-user.target", "Names": []string{"multi-user.target"},
			"LoadState": "loaded", "ActiveState": "active", "SubState": "active",
		}
		m := newManager(t, bus, Config{ProtectedUnits: []string{}})
		if _, err := m.ControlUnit(context.Background(), "multi-user.target", agentv1.UnitOperation_UNIT_OPERATION_START); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !slices.Contains(bus.calls, "start/replace multi-user.target") {
			t.Fatalf("calls = %v", bus.calls)
		}
	})
}

func TestBlockedTargetProtectedFlag(t *testing.T) {
	bus := newFake()
	bus.units = append(bus.units, dbus.UnitStatus{Name: "reboot.target", LoadState: "loaded", ActiveState: "inactive", SubState: "dead"})
	bus.props["reboot.target"] = map[string]any{"Id": "reboot.target", "LoadState": "loaded", "ActiveState": "inactive", "SubState": "dead"}
	m := newManager(t, bus, Config{ProtectedUnits: []string{}})
	u, err := m.UnitStatus(context.Background(), "reboot.target")
	if err != nil {
		t.Fatal(err)
	}
	if !u.GetProtected() {
		t.Fatal("reboot.target must report Protected=true even with empty ProtectedUnits")
	}
	list, err := m.ListUnits(context.Background(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, lu := range list {
		if lu.GetName() == "reboot.target" {
			found = true
			if !lu.GetProtected() {
				t.Fatal("ListUnits reboot.target must report Protected=true")
			}
		}
	}
	if !found {
		t.Fatal("reboot.target missing from ListUnits")
	}
}

type deadlineBus struct {
	*fakeBus
	deadlines []bool
	fileErr   error
	fileHook  func(context.Context) error
}

func (d *deadlineBus) recordDeadline(ctx context.Context) {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := ctx.Deadline()
	d.deadlines = append(d.deadlines, ok)
}

func (d *deadlineBus) ListUnitsByPatternsContext(ctx context.Context, s, p []string) ([]dbus.UnitStatus, error) {
	d.recordDeadline(ctx)
	return d.fakeBus.ListUnitsByPatternsContext(ctx, s, p)
}

func (d *deadlineBus) ListUnitFilesByPatternsContext(ctx context.Context, s, p []string) ([]dbus.UnitFile, error) {
	d.recordDeadline(ctx)
	if d.fileHook != nil {
		if err := d.fileHook(ctx); err != nil {
			return nil, err
		}
	}
	if d.fileErr != nil {
		return nil, d.fileErr
	}
	return d.fakeBus.ListUnitFilesByPatternsContext(ctx, s, p)
}

func (d *deadlineBus) GetUnitPropertiesContext(ctx context.Context, unit string) (map[string]any, error) {
	d.recordDeadline(ctx)
	return d.fakeBus.GetUnitPropertiesContext(ctx, unit)
}

func (d *deadlineBus) GetUnitTypePropertiesContext(ctx context.Context, unit, typ string) (map[string]any, error) {
	d.recordDeadline(ctx)
	return d.fakeBus.GetUnitTypePropertiesContext(ctx, unit, typ)
}

func (d *deadlineBus) EnableUnitFilesContext(ctx context.Context, files []string, runtime, force bool) (bool, []dbus.EnableUnitFileChange, error) {
	d.recordDeadline(ctx)
	return d.fakeBus.EnableUnitFilesContext(ctx, files, runtime, force)
}

func (d *deadlineBus) DisableUnitFilesContext(ctx context.Context, files []string, runtime bool) ([]dbus.DisableUnitFileChange, error) {
	d.recordDeadline(ctx)
	return d.fakeBus.DisableUnitFilesContext(ctx, files, runtime)
}

func (d *deadlineBus) ReloadContext(ctx context.Context) error {
	d.recordDeadline(ctx)
	return d.fakeBus.ReloadContext(ctx)
}

func TestDBusContextTimeoutsAndDialLifetime(t *testing.T) {
	// Verify every D-Bus call receives a bounded context even when the caller
	// passes context.Background(), and that dialing does not tie the cached
	// connection's context to the first caller's context.
	var dialCtx context.Context
	db := &deadlineBus{fakeBus: newFake()}
	m, err := New(Config{JobTimeoutSeconds: 5}, func(ctx context.Context) (Bus, error) {
		dialCtx = ctx
		return db, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	if _, err := m.ListUnits(context.Background(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if dialCtx.Err() != nil {
		t.Fatal("cached bus dial context must remain active after first call returns")
	}
	if _, err := m.UnitStatus(context.Background(), "nginx.service"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ControlUnit(context.Background(), "nginx.service", agentv1.UnitOperation_UNIT_OPERATION_ENABLE); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ControlUnit(context.Background(), "nginx.service", agentv1.UnitOperation_UNIT_OPERATION_DISABLE); err != nil {
		t.Fatal(err)
	}
	if len(db.deadlines) == 0 {
		t.Fatal("no D-Bus calls recorded")
	}
	for i, hasDeadline := range db.deadlines {
		if !hasDeadline {
			t.Errorf("D-Bus call %d missing context deadline", i)
		}
	}

	// ListUnitFiles errors are ignored unless callCtx ended.
	db.fileErr = errors.New("not supported")
	if _, err := m.ListUnits(context.Background(), nil, nil); err != nil {
		t.Fatalf("non-context ListUnitFiles error must be ignored: %v", err)
	}
	db.fileErr = nil
	db.fileHook = func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	fileTimeoutCtx, fileCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer fileCancel()
	if _, err := m.ListUnits(fileTimeoutCtx, nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected ListUnitFiles DeadlineExceeded, got %v", err)
	}
	db.fileHook = nil

	// Pre-expired context fails cleanly before touching the bus.
	expiredCtx, expCancel := context.WithTimeout(context.Background(), 0)
	defer expCancel()
	if _, err := m.ListUnits(expiredCtx, nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}

	// Closing manager cancels the cached bus dial context.
	m.Close()
	if dialCtx.Err() == nil {
		t.Fatal("Close must cancel cached bus dial context")
	}

	// A dial blocked while caller ctx times out aborts promptly.
	dialCanceled := make(chan struct{})
	m2, err := New(Config{JobTimeoutSeconds: 5}, func(ctx context.Context) (Bus, error) {
		<-ctx.Done()
		close(dialCanceled)
		return nil, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	tctx, tcancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer tcancel()
	if _, err := m2.ListUnits(tctx, nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("dial timeout err = %v, want DeadlineExceeded", err)
	}
	select {
	case <-dialCanceled:
	case <-time.After(time.Second):
		t.Fatal("dial context was not canceled when caller context timed out")
	}
}
