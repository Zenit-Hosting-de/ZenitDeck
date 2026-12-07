package packages

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type fakeManager struct {
	name     string
	list     *pkgmgr.UpgradeList
	report   *pkgmgr.Report
	err      error
	lines    []string
	gotMode  pkgmgr.Mode
	gotNames []string
	deadline time.Duration
	reboot   *pkgmgr.RebootInfo
	refresh  int
}

func (f *fakeManager) Name() string { return f.name }
func (f *fakeManager) Refresh(context.Context) error {
	f.refresh++
	return nil
}
func (f *fakeManager) ListUpgrades(_ context.Context, sec bool) (*pkgmgr.UpgradeList, error) {
	if sec {
		return &pkgmgr.UpgradeList{Manager: f.name, Upgrades: f.list.Upgrades[:1]}, nil
	}
	return f.list, nil
}
func (f *fakeManager) Upgrade(ctx context.Context, m pkgmgr.Mode, names []string, _ bool, progress func(string)) (*pkgmgr.Report, error) {
	f.gotMode, f.gotNames = m, names
	if dl, ok := ctx.Deadline(); ok {
		f.deadline = time.Until(dl)
	}
	for _, l := range f.lines {
		progress(l)
	}
	return f.report, f.err
}
func (f *fakeManager) RebootStatus(context.Context) (*pkgmgr.RebootInfo, error) { return f.reboot, nil }

func env(pa *agentv1.PackageAction) *agentv1.ActionEnvelope {
	return &agentv1.ActionEnvelope{ActionId: "a1", Action: &agentv1.ActionEnvelope_Packages{Packages: pa}}
}

func upgrade(mode agentv1.PackageAction_Upgrade_Mode, names []string, timeout uint32) *agentv1.ActionEnvelope {
	return env(&agentv1.PackageAction{Op: &agentv1.PackageAction_Upgrade_{Upgrade: &agentv1.PackageAction_Upgrade{Mode: mode, Names: names, TimeoutSeconds: timeout}}})
}

func reboot(delay uint32, msg string) *agentv1.ActionEnvelope {
	return env(&agentv1.PackageAction{Op: &agentv1.PackageAction_Reboot_{Reboot: &agentv1.PackageAction_Reboot{DelaySeconds: delay, Message: msg}}})
}

func newHandler(t *testing.T, m pkgmgr.Manager) *Handler {
	t.Helper()
	root := t.TempDir()
	sys := &pkgmgr.System{Root: root, Runner: nopRunner{}}
	h := &Handler{Manager: m, Sys: sys, Cfg: pkgmgr.DefaultConfig()}
	g := &pkgmgr.Guard{}
	h.Rebooter = &pkgmgr.Rebooter{Sys: sys, Method: pkgmgr.RebootTimer, Guard: g, AfterFunc: func(time.Duration, func()) *time.Timer { return nil }}
	return h
}

type nopRunner struct{}

func (nopRunner) Run(context.Context, pkgmgr.Command) (pkgmgr.Result, error) {
	return pkgmgr.Result{}, nil
}

func TestCapabilityAndRegister(t *testing.T) {
	h := newHandler(t, &fakeManager{name: "apt"})
	if h.Capability() != config.CapabilityPackages {
		t.Errorf("capability = %q", h.Capability())
	}
	d := actions.NewDispatcher()
	Register(d, h)
	if got, ok := d.Lookup("packages"); !ok || got != h {
		t.Error("handler not registered under \"packages\"")
	}
	if h.ManagerName() != "apt" || (&Handler{}).ManagerName() != "" || (*Handler)(nil).ManagerName() != "" {
		t.Error("ManagerName")
	}
	// The local policy decides.
	if (config.Policy{Packages: false}).Allows(h.Capability()) {
		t.Error("policy packages=false must deny")
	}
}

func TestValidate(t *testing.T) {
	apt := newHandler(t, &fakeManager{name: "apt"})
	pacman := newHandler(t, &fakeManager{name: "pacman"})
	none := newHandler(t, nil)
	refresh := env(&agentv1.PackageAction{Op: &agentv1.PackageAction_Refresh_{Refresh: &agentv1.PackageAction_Refresh{}}})
	status := env(&agentv1.PackageAction{Op: &agentv1.PackageAction_RebootStatus_{RebootStatus: &agentv1.PackageAction_RebootStatus{}}})
	tests := []struct {
		name string
		h    *Handler
		env  *agentv1.ActionEnvelope
		ok   bool
	}{
		{"refresh", apt, refresh, true},
		{"refresh without manager", none, refresh, false},
		{"reboot status without manager", none, status, true},
		{"list", apt, env(&agentv1.PackageAction{Op: &agentv1.PackageAction_ListUpgrades_{ListUpgrades: &agentv1.PackageAction_ListUpgrades{SecurityOnly: true}}}), true},
		{"empty action", apt, env(&agentv1.PackageAction{}), false},
		{"no package action", apt, &agentv1.ActionEnvelope{}, false},
		{"upgrade all", apt, upgrade(agentv1.PackageAction_Upgrade_MODE_ALL, nil, 0), true},
		{"upgrade unspecified", apt, upgrade(agentv1.PackageAction_Upgrade_MODE_UNSPECIFIED, nil, 0), false},
		{"upgrade all with names", apt, upgrade(agentv1.PackageAction_Upgrade_MODE_ALL, []string{"curl"}, 0), false},
		{"upgrade names", apt, upgrade(agentv1.PackageAction_Upgrade_MODE_NAMES, []string{"curl", "libc6:amd64"}, 0), true},
		{"upgrade names empty", apt, upgrade(agentv1.PackageAction_Upgrade_MODE_NAMES, nil, 0), false},
		{"upgrade names injection", apt, upgrade(agentv1.PackageAction_Upgrade_MODE_NAMES, []string{"--allow-unauthenticated"}, 0), false},
		{"upgrade names shell", apt, upgrade(agentv1.PackageAction_Upgrade_MODE_NAMES, []string{"curl;reboot"}, 0), false},
		{"upgrade timeout max", apt, upgrade(agentv1.PackageAction_Upgrade_MODE_SECURITY, nil, 240*60), true},
		{"upgrade timeout too long", apt, upgrade(agentv1.PackageAction_Upgrade_MODE_SECURITY, nil, 240*60+1), false},
		{"pacman all", pacman, upgrade(agentv1.PackageAction_Upgrade_MODE_ALL, nil, 0), true},
		{"pacman security", pacman, upgrade(agentv1.PackageAction_Upgrade_MODE_SECURITY, nil, 0), false},
		{"pacman names", pacman, upgrade(agentv1.PackageAction_Upgrade_MODE_NAMES, []string{"openssl"}, 0), false},
		{"upgrade without manager", none, upgrade(agentv1.PackageAction_Upgrade_MODE_ALL, nil, 0), false},
		{"reboot", apt, reboot(60, "Kernel-Update"), true},
		{"reboot without manager", none, reboot(5, ""), true},
		{"reboot too fast", apt, reboot(4, ""), false},
		{"reboot too late", apt, reboot(3601, ""), false},
		{"reboot control chars", apt, reboot(60, "a\nb"), false},
	}
	for _, tt := range tests {
		if err := tt.h.Validate(tt.env); (err == nil) != tt.ok {
			t.Errorf("%s: err = %v", tt.name, err)
		}
	}
}

func TestExecuteList(t *testing.T) {
	refreshed := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	m := &fakeManager{name: "apt", list: &pkgmgr.UpgradeList{
		Manager: "apt", RefreshedAt: refreshed, SecurityInfoAvailable: true,
		Upgrades: []pkgmgr.Upgrade{
			{Name: "libssl3", Arch: "amd64", CurrentVersion: "1", CandidateVersion: "2", Repository: "bookworm-security", Security: true},
			{Name: "tzdata", Arch: "all", CurrentVersion: "a", CandidateVersion: "b"},
		},
	}}
	h := newHandler(t, m)
	res, err := h.Execute(context.Background(), env(&agentv1.PackageAction{Op: &agentv1.PackageAction_Refresh_{Refresh: &agentv1.PackageAction_Refresh{}}}), func(string, uint32) {})
	if err != nil {
		t.Fatal(err)
	}
	ul := res.GetUpgrades()
	if m.refresh != 1 || len(ul.GetUpgrades()) != 2 || !ul.GetRefreshedAt().AsTime().Equal(refreshed) || ul.GetManager() != "apt" || !ul.GetSecurityInfoAvailable() {
		t.Errorf("got %v", ul)
	}
	if u := ul.GetUpgrades()[0]; u.GetName() != "libssl3" || !u.GetSecurity() || u.GetRepository() != "bookworm-security" {
		t.Errorf("upgrade = %v", u)
	}
	res, err = h.Execute(context.Background(), env(&agentv1.PackageAction{Op: &agentv1.PackageAction_ListUpgrades_{ListUpgrades: &agentv1.PackageAction_ListUpgrades{SecurityOnly: true}}}), nil)
	if err != nil || len(res.GetUpgrades().GetUpgrades()) != 1 {
		t.Errorf("security only: %v %v", res, err)
	}
}

func TestExecuteUpgrade(t *testing.T) {
	tests := []struct {
		name       string
		env        *agentv1.ActionEnvelope
		report     *pkgmgr.Report
		err        error
		wantMode   pkgmgr.Mode
		wantErr    bool
		wantReport bool
		wantTO     time.Duration
	}{
		{
			name: "ok", env: upgrade(agentv1.PackageAction_Upgrade_MODE_SECURITY, nil, 0),
			report:   &pkgmgr.Report{Upgraded: []string{"libssl3"}, LogTail: "done\n", RebootRequired: true},
			wantMode: pkgmgr.ModeSecurity, wantReport: true, wantTO: time.Hour,
		},
		{
			name: "partial failure keeps report", env: upgrade(agentv1.PackageAction_Upgrade_MODE_NAMES, []string{"a", "b"}, 120),
			report: &pkgmgr.Report{Upgraded: []string{"a"}, Failed: []string{"b"}, ExitCode: 100},
			err:    errors.New("apt-get exited with status 100: E: dpkg error"), wantMode: pkgmgr.ModeNames, wantReport: true, wantTO: 2 * time.Minute,
		},
		{
			name: "busy", env: upgrade(agentv1.PackageAction_Upgrade_MODE_ALL, nil, 0),
			err: pkgmgr.ErrBusy, wantMode: pkgmgr.ModeAll, wantErr: true, wantTO: time.Hour,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &fakeManager{name: "apt", report: tt.report, err: tt.err, lines: []string{"Reading package lists...", "Setting up libssl3"}}
			h := newHandler(t, m)
			h.Cfg.ProgressIntervalMS = 100
			var mu sync.Mutex
			var progress []string
			res, err := h.Execute(context.Background(), tt.env, func(msg string, _ uint32) { mu.Lock(); progress = append(progress, msg); mu.Unlock() })
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v", err)
			}
			if m.gotMode != tt.wantMode {
				t.Errorf("mode = %v", m.gotMode)
			}
			if m.deadline > tt.wantTO || m.deadline < tt.wantTO-time.Minute {
				t.Errorf("deadline %s, want ~%s", m.deadline, tt.wantTO)
			}
			mu.Lock()
			if joined := strings.Join(progress, "\n"); !strings.Contains(joined, "Setting up libssl3") {
				t.Errorf("progress %q", progress)
			}
			mu.Unlock()
			if !tt.wantReport {
				return
			}
			rep := res.GetUpgradeReport()
			if rep == nil {
				t.Fatal("no report")
			}
			if strings.Join(rep.GetUpgraded(), ",") != strings.Join(tt.report.Upgraded, ",") ||
				strings.Join(rep.GetFailed(), ",") != strings.Join(tt.report.Failed, ",") ||
				rep.GetRebootRequired() != tt.report.RebootRequired || rep.GetExitCode() != int32(tt.report.ExitCode) {
				t.Errorf("report %v", rep)
			}
			if (tt.err != nil) != (rep.GetError() != "") {
				t.Errorf("report error %q", rep.GetError())
			}
		})
	}
}

func TestExecuteUpgradeTimeout(t *testing.T) {
	m := &fakeManager{name: "apt", report: &pkgmgr.Report{}, err: context.DeadlineExceeded}
	h := newHandler(t, m)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, err := h.Execute(ctx, upgrade(agentv1.PackageAction_Upgrade_MODE_ALL, nil, 0), func(string, uint32) {})
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestExecuteReboot(t *testing.T) {
	m := &fakeManager{name: "apt", reboot: &pkgmgr.RebootInfo{Required: true, Reasons: []string{"restart required by packages: libc6"}, RunningKernel: "6.1.0-40-amd64"}}
	h := newHandler(t, m)
	// systemctl must exist for the timer method.
	p := filepath.Join(h.Sys.Root, "usr/bin/systemctl")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	res, err := h.Execute(context.Background(), reboot(30, "Kernel-Update"), func(string, uint32) {})
	if err != nil {
		t.Fatal(err)
	}
	ri := res.GetRebootInfo()
	at := ri.GetRebootScheduledAt().AsTime()
	if !ri.GetRequired() || at.Before(before.Add(29*time.Second)) || at.After(time.Now().Add(31*time.Second)) {
		t.Errorf("reboot info %v", ri)
	}
	if _, err := h.Execute(context.Background(), reboot(30, ""), func(string, uint32) {}); !errors.Is(err, pkgmgr.ErrRebootScheduled) {
		t.Errorf("second reboot: %v", err)
	}

	res, err = h.Execute(context.Background(), env(&agentv1.PackageAction{Op: &agentv1.PackageAction_RebootStatus_{RebootStatus: &agentv1.PackageAction_RebootStatus{}}}), nil)
	if err != nil || res.GetRebootInfo().GetRunningKernel() != "6.1.0-40-amd64" || res.GetRebootInfo().GetRebootScheduledAt() != nil {
		t.Errorf("status %v %v", res, err)
	}
}

func TestNewDetects(t *testing.T) {
	cfg := pkgmgr.DefaultConfig()
	cfg.Manager = "none"
	h, err := New(cfg, &pkgmgr.System{Root: t.TempDir(), Runner: nopRunner{}})
	if err != nil || h.Manager != nil || h.Rebooter == nil {
		t.Errorf("got %+v, %v", h, err)
	}
	cfg.Manager = "apt"
	if _, err := New(cfg, &pkgmgr.System{Root: t.TempDir(), Runner: nopRunner{}}); err == nil {
		t.Error("configured but missing apt-get must fail")
	}
	cfg.ExecTimeoutMinutes = 0
	if _, err := New(cfg, nil); err == nil {
		t.Error("invalid config must fail")
	}
}

// TestDispatcherIntegration runs the handler through actions.Execute.
func TestDispatcherIntegration(t *testing.T) {
	m := &fakeManager{name: "dnf", report: &pkgmgr.Report{Upgraded: []string{"curl"}}}
	h := newHandler(t, m)
	res := actions.Execute(context.Background(), &actions.Accepted{Envelope: upgrade(agentv1.PackageAction_Upgrade_MODE_ALL, nil, 0), Kind: Kind, Handler: h}, nil)
	if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_OK || res.GetActionId() != "a1" || res.GetUpgradeReport().GetUpgraded()[0] != "curl" {
		t.Errorf("result %v", res)
	}
}
