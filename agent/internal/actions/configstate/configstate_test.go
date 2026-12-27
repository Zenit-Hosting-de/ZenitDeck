package configstate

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
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/sysctl"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/timesync"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func newSysctl(t *testing.T) (*sysctl.Sysctl, string) {
	t.Helper()
	root := t.TempDir()
	for p, v := range map[string]string{"net/ipv4/ip_forward": "0\n", "vm/swappiness": "60\n", "kernel/core_pattern": "core\n"} {
		full := filepath.Join(root, "proc/sys", p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s, err := sysctl.New(root, sysctl.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	return s, root
}

type fakeTimeSync struct {
	st         *timesync.Status
	err        error
	configured []string
}

func (f *fakeTimeSync) Status(context.Context) (*timesync.Status, error) { return f.st, f.err }
func (f *fakeTimeSync) Configure(_ context.Context, s []string) (*timesync.Status, error) {
	f.configured = s
	return f.st, f.err
}

type fakeState struct {
	versions map[string]string
	report   *pkgmgr.Report
	err      error
	lines    []string
}

func (f *fakeState) ManagerName() string { return "apt" }
func (f *fakeState) ValidateQuery(names []string) error {
	return pkgmgr.ValidateStateNames("apt", names)
}
func (f *fakeState) ValidateEnsure(install, remove []string, _ uint32) error {
	if len(install)+len(remove) == 0 {
		return errors.New("nothing to install or remove")
	}
	return nil
}
func (f *fakeState) Query(context.Context, []string) (map[string]string, error) {
	return f.versions, f.err
}
func (f *fakeState) Ensure(_ context.Context, _, _ []string, _ uint32, progress func(string)) (*pkgmgr.Report, error) {
	for _, l := range f.lines {
		progress(l)
	}
	return f.report, f.err
}

func sysctlEnv(a *agentv1.SysctlAction) *agentv1.ActionEnvelope {
	return &agentv1.ActionEnvelope{ActionId: "a1", Action: &agentv1.ActionEnvelope_Sysctl{Sysctl: a}}
}

func getKeys(keys ...string) *agentv1.ActionEnvelope {
	return sysctlEnv(&agentv1.SysctlAction{Op: &agentv1.SysctlAction_Get_{Get: &agentv1.SysctlAction_Get{Keys: keys}}})
}

func apply(values map[string]string, persist bool) *agentv1.ActionEnvelope {
	return sysctlEnv(&agentv1.SysctlAction{Op: &agentv1.SysctlAction_Apply_{Apply: &agentv1.SysctlAction_Apply{Values: values, Persist: persist}}})
}

func timeStatus() *agentv1.ActionEnvelope {
	return &agentv1.ActionEnvelope{ActionId: "a1", Action: &agentv1.ActionEnvelope_TimeSync{TimeSync: &agentv1.TimeSyncAction{
		Op: &agentv1.TimeSyncAction_Status_{Status: &agentv1.TimeSyncAction_Status{}}}}}
}

func timeConfigure(servers ...string) *agentv1.ActionEnvelope {
	return &agentv1.ActionEnvelope{ActionId: "a1", Action: &agentv1.ActionEnvelope_TimeSyncConfigure{TimeSyncConfigure: &agentv1.TimeSyncConfigure{Servers: servers}}}
}

func pkgQuery(names ...string) *agentv1.ActionEnvelope {
	return &agentv1.ActionEnvelope{ActionId: "a1", Action: &agentv1.ActionEnvelope_PackageState{PackageState: &agentv1.PackageStateAction{
		Op: &agentv1.PackageStateAction_Query_{Query: &agentv1.PackageStateAction_Query{Names: names}}}}}
}

func pkgEnsure(install, remove []string) *agentv1.ActionEnvelope {
	return &agentv1.ActionEnvelope{ActionId: "a1", Action: &agentv1.ActionEnvelope_PackageState{PackageState: &agentv1.PackageStateAction{
		Op: &agentv1.PackageStateAction_Ensure_{Ensure: &agentv1.PackageStateAction_Ensure{Install: install, Remove: remove}}}}}
}

type fixture struct {
	d     *actions.Dispatcher
	ts    *fakeTimeSync
	ps    *fakeState
	root  string
	sysct *sysctl.Sysctl
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	s, root := newSysctl(t)
	f := &fixture{
		d:    actions.NewDispatcher(),
		ts:   &fakeTimeSync{st: &timesync.Status{Service: "chrony", Synchronized: true, OffsetSeconds: -0.5, Servers: []string{"192.0.2.1"}, Timezone: "Europe/Berlin"}},
		ps:   &fakeState{versions: map[string]string{"curl": "8.0", "nginx": ""}},
		root: root, sysct: s,
	}
	Register(f.d, s, f.ts, f.ps, pkgmgr.DefaultConfig())
	return f
}

func TestRegisterAndCapabilities(t *testing.T) {
	f := newFixture(t)
	want := map[string]config.Capability{
		"sysctl": CapabilitySystem, "time_sync": CapabilitySystem,
		"time_sync_configure": CapabilitySystem, "package_state": config.CapabilityPackages,
	}
	for kind, c := range want {
		h, ok := f.d.Lookup(kind)
		if !ok {
			t.Fatalf("%s not registered", kind)
		}
		if h.Capability() != c {
			t.Errorf("%s capability %q, want %q", kind, h.Capability(), c)
		}
	}
}

func TestValidate(t *testing.T) {
	f := newFixture(t)
	tests := []struct {
		name string
		env  *agentv1.ActionEnvelope
		want string // "" = ok
	}{
		{"sysctl get", getKeys("net.ipv4.ip_forward", "vm/swappiness"), ""},
		{"sysctl get unknown", getKeys("net.ipv4.nope"), "unknown sysctl key"},
		{"sysctl get denied", getKeys("kernel.core_pattern"), "denied"},
		{"sysctl get injection", getKeys("../../etc/shadow"), "invalid"},
		{"sysctl apply", apply(map[string]string{"vm.swappiness": "10"}, true), ""},
		{"sysctl apply newline", apply(map[string]string{"vm.swappiness": "10\nx=1"}, true), "control character"},
		{"sysctl apply empty", apply(nil, false), "no sysctl keys"},
		{"sysctl without op", sysctlEnv(&agentv1.SysctlAction{}), "without operation"},
		{"time status", timeStatus(), ""},
		{"time without op", &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_TimeSync{TimeSync: &agentv1.TimeSyncAction{}}}, "without operation"},
		{"time configure", timeConfigure("ntp.example.com", "192.0.2.1"), ""},
		{"time configure invalid", timeConfigure("ntp.example.com;reboot"), "invalid time server"},
		{"time configure empty", timeConfigure(), "no time servers"},
		{"pkg query", pkgQuery("curl", "nginx"), ""},
		{"pkg query invalid", pkgQuery("--force"), "invalid package name"},
		{"pkg ensure", pkgEnsure([]string{"curl"}, nil), ""},
		{"pkg ensure empty", pkgEnsure(nil, nil), "nothing"},
		{"pkg without op", &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_PackageState{PackageState: &agentv1.PackageStateAction{}}}, "without operation"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, ok := f.d.Lookup(actions.Kind(tt.env))
			if !ok {
				t.Fatalf("no handler for %q", actions.Kind(tt.env))
			}
			err := h.Validate(tt.env)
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
	// Missing time sync configuration.
	if err := (TimeSyncConfigureHandler{}).Validate(&agentv1.ActionEnvelope{}); err == nil {
		t.Error("missing configure accepted")
	}
}

func TestExecute(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(f *fixture)
		env     *agentv1.ActionEnvelope
		status  agentv1.ResultStatus
		want    *agentv1.ActionResult
		errLike string
		check   func(t *testing.T, f *fixture)
	}{
		{
			name: "sysctl get", env: getKeys("net.ipv4.ip_forward"), status: agentv1.ResultStatus_RESULT_STATUS_OK,
			want: &agentv1.ActionResult{Result: &agentv1.ActionResult_SysctlValues{SysctlValues: &agentv1.SysctlValues{Values: map[string]string{"net.ipv4.ip_forward": "0"}}}},
		},
		{
			name: "sysctl apply persist", env: apply(map[string]string{"vm.swappiness": "10"}, true), status: agentv1.ResultStatus_RESULT_STATUS_OK,
			want: &agentv1.ActionResult{Result: &agentv1.ActionResult_SysctlValues{SysctlValues: &agentv1.SysctlValues{Values: map[string]string{"vm.swappiness": "10"}}}},
			check: func(t *testing.T, f *fixture) {
				b, err := os.ReadFile(filepath.Join(f.root, sysctl.DefaultDropIn))
				if err != nil || !strings.Contains(string(b), "vm.swappiness = 10\n") {
					t.Errorf("drop-in %q %v", b, err)
				}
			},
		},
		{
			name: "time status", env: timeStatus(), status: agentv1.ResultStatus_RESULT_STATUS_OK,
			want: &agentv1.ActionResult{Result: &agentv1.ActionResult_TimeSyncStatus{TimeSyncStatus: &agentv1.TimeSyncStatus{
				Service: "chrony", Synchronized: true, OffsetSeconds: -0.5, Servers: []string{"192.0.2.1"}, Timezone: "Europe/Berlin"}}},
		},
		{
			name: "time status error", setup: func(f *fixture) { f.ts.err = errors.New("boom") },
			env: timeStatus(), status: agentv1.ResultStatus_RESULT_STATUS_ERROR, errLike: "boom",
		},
		{
			name: "time configure", env: timeConfigure("ntp.example.com"), status: agentv1.ResultStatus_RESULT_STATUS_OK,
			want: &agentv1.ActionResult{Result: &agentv1.ActionResult_TimeSyncStatus{TimeSyncStatus: &agentv1.TimeSyncStatus{
				Service: "chrony", Synchronized: true, OffsetSeconds: -0.5, Servers: []string{"192.0.2.1"}, Timezone: "Europe/Berlin"}}},
			check: func(t *testing.T, f *fixture) {
				if !reflect.DeepEqual(f.ts.configured, []string{"ntp.example.com"}) {
					t.Errorf("configured %v", f.ts.configured)
				}
			},
		},
		{
			name: "pkg query", env: pkgQuery("curl", "nginx"), status: agentv1.ResultStatus_RESULT_STATUS_OK,
			want: &agentv1.ActionResult{Result: &agentv1.ActionResult_PackageStates{PackageStates: &agentv1.PackageStates{
				InstalledVersions: map[string]string{"curl": "8.0", "nginx": ""}, Manager: "apt"}}},
		},
		{
			name: "pkg ensure partial failure", env: pkgEnsure([]string{"curl", "nope"}, nil),
			setup: func(f *fixture) {
				f.ps.report = &pkgmgr.Report{Upgraded: []string{"curl"}, Failed: []string{"nope"}, ExitCode: 100, LogTail: "E: Unable to locate package nope\n"}
				f.ps.err = errors.New("apt install exited with status 100")
				f.ps.lines = []string{"Reading package lists..."}
			},
			status: agentv1.ResultStatus_RESULT_STATUS_OK,
			want: &agentv1.ActionResult{Result: &agentv1.ActionResult_UpgradeReport{UpgradeReport: &agentv1.UpgradeReport{
				Upgraded: []string{"curl"}, Failed: []string{"nope"}, ExitCode: 100,
				LogTail: "E: Unable to locate package nope\n", Error: "apt install exited with status 100"}}},
		},
		{
			name: "pkg ensure busy", env: pkgEnsure([]string{"curl"}, nil),
			setup:  func(f *fixture) { f.ps.err = pkgmgr.ErrBusy },
			status: agentv1.ResultStatus_RESULT_STATUS_ERROR, errLike: "busy",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			if tt.setup != nil {
				tt.setup(f)
			}
			h, _ := f.d.Lookup(actions.Kind(tt.env))
			if err := h.Validate(tt.env); err != nil {
				t.Fatal(err)
			}
			var progress []string
			res := actions.Execute(context.Background(), &actions.Accepted{Envelope: tt.env, Handler: h}, func(m string, _ uint32) { progress = append(progress, m) })
			if res.GetStatus() != tt.status || res.GetActionId() != "a1" {
				t.Fatalf("status %v id %q err %q", res.GetStatus(), res.GetActionId(), res.GetError())
			}
			if tt.errLike != "" && !strings.Contains(res.GetError(), tt.errLike) {
				t.Errorf("error %q, want %q", res.GetError(), tt.errLike)
			}
			if tt.want != nil {
				tt.want.ActionId, tt.want.Status = "a1", tt.status
				if !proto.Equal(res, tt.want) {
					t.Errorf("result\n%v\nwant\n%v", res, tt.want)
				}
			}
			if tt.check != nil {
				tt.check(t, f)
			}
			if len(f.ps.lines) > 0 && len(progress) == 0 {
				t.Error("package output not forwarded as progress")
			}
		})
	}
}

func TestExecuteCanceled(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h, _ := f.d.Lookup("sysctl")
	res := actions.Execute(ctx, &actions.Accepted{Envelope: getKeys("vm.swappiness"), Handler: h}, nil)
	if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_CANCELED {
		t.Errorf("status %v", res.GetStatus())
	}
	f.ps.report, f.ps.err = &pkgmgr.Report{Failed: []string{"curl"}}, context.Canceled
	h, _ = f.d.Lookup("package_state")
	res = actions.Execute(ctx, &actions.Accepted{Envelope: pkgEnsure([]string{"curl"}, nil), Handler: h}, nil)
	if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_CANCELED {
		t.Errorf("package status %v", res.GetStatus())
	}
}

type ctxKey struct{}

type fakeSysctlWithCtx struct {
	gotCtx      context.Context
	usedCtx     bool
	usedLegacy  bool
	gotValues   map[string]string
	gotPersist  bool
	returnError error
}

func (f *fakeSysctlWithCtx) ValidateKeys([]string) error            { return nil }
func (f *fakeSysctlWithCtx) ValidateValues(map[string]string) error { return nil }
func (f *fakeSysctlWithCtx) Get(keys []string) (map[string]string, error) {
	return map[string]string{}, nil
}
func (f *fakeSysctlWithCtx) Apply(map[string]string, bool) (map[string]string, error) {
	f.usedLegacy = true
	return map[string]string{}, f.returnError
}
func (f *fakeSysctlWithCtx) ApplyContext(ctx context.Context, values map[string]string, persist bool) (map[string]string, error) {
	f.usedCtx = true
	f.gotCtx = ctx
	f.gotValues = values
	f.gotPersist = persist
	return values, f.returnError
}

type fakeSysctlLegacy struct {
	usedLegacy bool
}

func (f *fakeSysctlLegacy) ValidateKeys([]string) error            { return nil }
func (f *fakeSysctlLegacy) ValidateValues(map[string]string) error { return nil }
func (f *fakeSysctlLegacy) Get([]string) (map[string]string, error) {
	return map[string]string{}, nil
}
func (f *fakeSysctlLegacy) Apply(values map[string]string, _ bool) (map[string]string, error) {
	f.usedLegacy = true
	return values, nil
}

func TestSysctlApplyContextWiring(t *testing.T) {
	fs := &fakeSysctlWithCtx{}
	h := SysctlHandler{Sysctl: fs}
	ctx := context.WithValue(context.Background(), ctxKey{}, "marker")
	env := apply(map[string]string{"vm.swappiness": "10"}, true)
	res, err := h.Execute(ctx, env, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !fs.usedCtx || fs.usedLegacy {
		t.Fatalf("usedCtx=%v usedLegacy=%v, want ApplyContext", fs.usedCtx, fs.usedLegacy)
	}
	if fs.gotCtx.Value(ctxKey{}) != "marker" || !fs.gotPersist {
		t.Fatalf("ctx=%v persist=%v", fs.gotCtx.Value(ctxKey{}), fs.gotPersist)
	}
	if res.GetSysctlValues().GetValues()["vm.swappiness"] != "10" {
		t.Fatalf("result = %v", res)
	}

	// Legacy Sysctl without ApplyContext falls back to Apply.
	legacy := &fakeSysctlLegacy{}
	if _, err := (SysctlHandler{Sysctl: legacy}).Execute(context.Background(), env, nil); err != nil {
		t.Fatal(err)
	}
	if !legacy.usedLegacy {
		t.Fatal("legacy Apply was not called")
	}

	// Real *sysctl.Sysctl honors canceled context via ApplyContext.
	sc, root := newSysctl(t)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (SysctlHandler{Sysctl: sc}).Execute(canceled, apply(map[string]string{"vm.swappiness": "10"}, true), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled err = %v", err)
	}
	b, err := os.ReadFile(filepath.Join(root, "proc/sys/vm/swappiness"))
	if err != nil || string(b) != "60\n" {
		t.Fatalf("swappiness changed despite cancel: %q %v", b, err)
	}
}

func TestNilDepsCtxProgressAndEdgeCases(t *testing.T) {
	var nilCtx context.Context
	if err := (SysctlHandler{}).Validate(getKeys("vm.swappiness")); err == nil {
		t.Fatal("nil sysctl Validate succeeded")
	}
	if _, err := (SysctlHandler{}).Execute(nilCtx, getKeys("vm.swappiness"), nil); err == nil {
		t.Fatal("nil sysctl Execute succeeded")
	}
	if _, err := (TimeSyncHandler{}).Execute(nilCtx, timeStatus(), nil); err == nil {
		t.Fatal("nil timesync Execute succeeded")
	}
	if _, err := (TimeSyncConfigureHandler{}).Execute(nilCtx, timeConfigure("ntp.example.com"), nil); err == nil {
		t.Fatal("nil timesync configure Execute succeeded")
	}
	if err := (PackageStateHandler{}).Validate(pkgQuery("curl")); err == nil {
		t.Fatal("nil package state Validate succeeded")
	}
	if _, err := (PackageStateHandler{}).Execute(nilCtx, pkgQuery("curl"), nil); err == nil {
		t.Fatal("nil package state Execute succeeded")
	}

	// Pre-canceled context short-circuits TimeSync and PackageState handlers.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	ts := &fakeTimeSync{st: &timesync.Status{Service: "chrony"}}
	if _, err := (TimeSyncHandler{TimeSync: ts}).Execute(canceled, timeStatus(), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("time status canceled err = %v", err)
	}
	if _, err := (TimeSyncConfigureHandler{TimeSync: ts}).Execute(canceled, timeConfigure("ntp.example.com"), nil); !errors.Is(err, context.Canceled) || len(ts.configured) != 0 {
		t.Fatalf("time configure canceled err=%v configured=%v", err, ts.configured)
	}
	ps := &fakeState{}
	if _, err := (PackageStateHandler{State: ps}).Execute(canceled, pkgQuery("curl"), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("pkg query canceled err = %v", err)
	}

	// Empty nil status/report without error fails cleanly instead of panicking.
	nilTS := &fakeTimeSync{}
	if _, err := (TimeSyncHandler{TimeSync: nilTS}).Execute(nilCtx, timeStatus(), nil); err == nil {
		t.Fatal("nil status accepted")
	}
	if _, err := (TimeSyncConfigureHandler{TimeSync: nilTS}).Execute(nilCtx, timeConfigure("ntp.example.com"), nil); err == nil {
		t.Fatal("nil configure status accepted")
	}
	if _, err := (PackageStateHandler{State: &fakeState{}}).Execute(nilCtx, pkgEnsure([]string{"curl"}, nil), nil); err == nil {
		t.Fatal("nil ensure report accepted")
	}

	// Direct Execute with nil ctx & progress, overflowing ProgressIntervalMS,
	// ExitCode clamping, and UTF-8 safe LogTail truncation.
	cfg := pkgmgr.DefaultConfig()
	cfg.ProgressIntervalMS = math.MaxInt
	tail := strings.Repeat("a", pkgmgr.MaxLogTail-1) + "éé"
	psHigh := &fakeState{
		report: &pkgmgr.Report{ExitCode: math.MaxInt, LogTail: tail},
		lines:  []string{"line1"},
	}
	res, err := (PackageStateHandler{State: psHigh, Cfg: cfg}).Execute(nilCtx, pkgEnsure([]string{"curl"}, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	rep := res.GetUpgradeReport()
	if rep.GetExitCode() != math.MaxInt32 {
		t.Fatalf("ExitCode = %d, want MaxInt32", rep.GetExitCode())
	}
	if len(rep.GetLogTail()) > pkgmgr.MaxLogTail || !utf8.ValidString(rep.GetLogTail()) {
		t.Fatalf("LogTail invalid or too long: len=%d valid=%v", len(rep.GetLogTail()), utf8.ValidString(rep.GetLogTail()))
	}
	if clampInt32(math.MinInt) != math.MinInt32 {
		t.Fatal("clampInt32(MinInt) failed")
	}
}

func TestHandlersConcurrent(t *testing.T) {
	f := newFixture(t)
	f.ps.report = &pkgmgr.Report{Upgraded: []string{"curl"}, LogTail: "ok"}
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				env := getKeys("vm.swappiness")
				if id%2 == 1 {
					env = pkgEnsure([]string{"curl"}, nil)
				}
				h, _ := f.d.Lookup(actions.Kind(env))
				res := actions.Execute(context.Background(), &actions.Accepted{Envelope: env, Handler: h}, func(string, uint32) {})
				if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_OK {
					errs <- errors.New(res.GetError())
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
