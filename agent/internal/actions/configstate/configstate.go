// Package configstate implements the action handlers for the configuration
// state that logical clusters keep in sync (Phase 1 step 5, shared cluster
// configuration with drift detection): the "sysctl", "time_sync",
// "time_sync_configure" and "package_state" fields of ActionEnvelope.action.
//
// Policy capabilities:
//   - sysctl, time_sync, time_sync_configure: "system" (policy.system,
//     config.CapabilitySystem).
//   - package_state: "packages" (config.CapabilityPackages).
//
// The Handler interface has one capability per action kind, so the
// read-only operations (sysctl get, time sync status, package query) are
// gated as well (fail closed).
package configstate

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"
	"unicode/utf8"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgstate"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/sysctl"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/timesync"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// CapabilitySystem is the policy capability of the sysctl and time sync
// handlers.
const CapabilitySystem = config.CapabilitySystem

// Action kinds (ActionEnvelope oneof field names).
const (
	KindSysctl            = "sysctl"
	KindTimeSync          = "time_sync"
	KindTimeSyncConfigure = "time_sync_configure"
	KindPackageState      = "package_state"
)

// progressMaxBytes bounds one ActionProgress message.
const progressMaxBytes = 8 << 10

// Sysctl is implemented by *sysctl.Sysctl.
type Sysctl interface {
	ValidateKeys(keys []string) error
	ValidateValues(values map[string]string) error
	Get(keys []string) (map[string]string, error)
	Apply(values map[string]string, persist bool) (map[string]string, error)
}

// TimeSync is implemented by *timesync.TimeSync.
type TimeSync interface {
	Status(ctx context.Context) (*timesync.Status, error)
	Configure(ctx context.Context, servers []string) (*timesync.Status, error)
}

// PackageState is implemented by *pkgstate.Service.
type PackageState interface {
	ManagerName() string
	ValidateQuery(names []string) error
	ValidateEnsure(install, remove []string, timeoutSeconds uint32) error
	Query(ctx context.Context, names []string) (map[string]string, error)
	Ensure(ctx context.Context, install, remove []string, timeoutSeconds uint32, progress func(string)) (*pkgmgr.Report, error)
}

type sysctlContextApplier interface {
	ApplyContext(ctx context.Context, values map[string]string, persist bool) (map[string]string, error)
}

var (
	_ Sysctl               = (*sysctl.Sysctl)(nil)
	_ sysctlContextApplier = (*sysctl.Sysctl)(nil)
	_ TimeSync             = (*timesync.TimeSync)(nil)
	_ PackageState         = (*pkgstate.Service)(nil)
)

// Register adds the four handlers to d. pkgCfg supplies the progress
// interval of package_state (packages.progress_interval_ms).
func Register(d *actions.Dispatcher, s Sysctl, ts TimeSync, ps PackageState, pkgCfg pkgmgr.Config) {
	d.Register(KindSysctl, SysctlHandler{Sysctl: s})
	d.Register(KindTimeSync, TimeSyncHandler{TimeSync: ts})
	d.Register(KindTimeSyncConfigure, TimeSyncConfigureHandler{TimeSync: ts})
	d.Register(KindPackageState, PackageStateHandler{State: ps, Cfg: pkgCfg})
}

// --- sysctl ----------------------------------------------------------------

// SysctlHandler handles SysctlAction.
type SysctlHandler struct{ Sysctl Sysctl }

// Capability implements actions.Handler.
func (SysctlHandler) Capability() config.Capability { return CapabilitySystem }

// Validate implements actions.Handler: syntax, deny list and existence of
// every key, value format.
func (h SysctlHandler) Validate(env *agentv1.ActionEnvelope) error {
	if h.Sysctl == nil {
		return errors.New("sysctl handler is not configured")
	}
	switch op := env.GetSysctl().GetOp().(type) {
	case *agentv1.SysctlAction_Get_:
		return h.Sysctl.ValidateKeys(op.Get.GetKeys())
	case *agentv1.SysctlAction_Apply_:
		return h.Sysctl.ValidateValues(op.Apply.GetValues())
	}
	return errors.New("sysctl action without operation")
}

// Execute implements actions.Handler.
func (h SysctlHandler) Execute(ctx context.Context, env *agentv1.ActionEnvelope, progress actions.ProgressFunc) (*agentv1.ActionResult, error) {
	if h.Sysctl == nil {
		return nil, errors.New("sysctl handler is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var (
		values map[string]string
		err    error
	)
	switch op := env.GetSysctl().GetOp().(type) {
	case *agentv1.SysctlAction_Get_:
		values, err = h.Sysctl.Get(op.Get.GetKeys())
	case *agentv1.SysctlAction_Apply_:
		if progress != nil {
			progress(fmt.Sprintf("applying %d kernel parameters", len(op.Apply.GetValues())), 0)
		}
		if ac, ok := h.Sysctl.(sysctlContextApplier); ok {
			values, err = ac.ApplyContext(ctx, op.Apply.GetValues(), op.Apply.GetPersist())
		} else {
			values, err = h.Sysctl.Apply(op.Apply.GetValues(), op.Apply.GetPersist())
		}
	default:
		return nil, errors.New("sysctl action without operation")
	}
	if err != nil {
		return nil, err
	}
	return &agentv1.ActionResult{Result: &agentv1.ActionResult_SysctlValues{SysctlValues: &agentv1.SysctlValues{Values: values}}}, nil
}

// --- time sync -------------------------------------------------------------

// TimeSyncHandler handles TimeSyncAction.
type TimeSyncHandler struct{ TimeSync TimeSync }

// Capability implements actions.Handler.
func (TimeSyncHandler) Capability() config.Capability { return CapabilitySystem }

// Validate implements actions.Handler.
func (TimeSyncHandler) Validate(env *agentv1.ActionEnvelope) error {
	if _, ok := env.GetTimeSync().GetOp().(*agentv1.TimeSyncAction_Status_); !ok {
		return errors.New("time sync action without operation")
	}
	return nil
}

// Execute implements actions.Handler.
func (h TimeSyncHandler) Execute(ctx context.Context, _ *agentv1.ActionEnvelope, _ actions.ProgressFunc) (*agentv1.ActionResult, error) {
	if h.TimeSync == nil {
		return nil, errors.New("time sync handler is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	st, err := h.TimeSync.Status(ctx)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, errors.New("time sync returned empty status")
	}
	return statusResult(st), nil
}

// TimeSyncConfigureHandler handles TimeSyncConfigure.
type TimeSyncConfigureHandler struct{ TimeSync TimeSync }

// Capability implements actions.Handler.
func (TimeSyncConfigureHandler) Capability() config.Capability { return CapabilitySystem }

// Validate implements actions.Handler.
func (TimeSyncConfigureHandler) Validate(env *agentv1.ActionEnvelope) error {
	c := env.GetTimeSyncConfigure()
	if c == nil {
		return errors.New("missing time sync configuration")
	}
	return timesync.ValidateServers(c.GetServers())
}

// Execute implements actions.Handler.
func (h TimeSyncConfigureHandler) Execute(ctx context.Context, env *agentv1.ActionEnvelope, progress actions.ProgressFunc) (*agentv1.ActionResult, error) {
	if h.TimeSync == nil {
		return nil, errors.New("time sync handler is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if progress != nil {
		progress("configuring time servers", 0)
	}
	st, err := h.TimeSync.Configure(ctx, env.GetTimeSyncConfigure().GetServers())
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, errors.New("time sync returned empty status")
	}
	return statusResult(st), nil
}

func statusResult(st *timesync.Status) *agentv1.ActionResult {
	return &agentv1.ActionResult{Result: &agentv1.ActionResult_TimeSyncStatus{TimeSyncStatus: &agentv1.TimeSyncStatus{
		Service: st.Service, Synchronized: st.Synchronized, OffsetSeconds: st.OffsetSeconds,
		Servers: st.Servers, Timezone: st.Timezone,
	}}}
}

// --- package state ---------------------------------------------------------

// PackageStateHandler handles PackageStateAction.
type PackageStateHandler struct {
	State PackageState
	Cfg   pkgmgr.Config
}

// Capability implements actions.Handler.
func (PackageStateHandler) Capability() config.Capability { return config.CapabilityPackages }

// Validate implements actions.Handler.
func (h PackageStateHandler) Validate(env *agentv1.ActionEnvelope) error {
	if h.State == nil {
		return errors.New("package state handler is not configured")
	}
	switch op := env.GetPackageState().GetOp().(type) {
	case *agentv1.PackageStateAction_Query_:
		return h.State.ValidateQuery(op.Query.GetNames())
	case *agentv1.PackageStateAction_Ensure_:
		e := op.Ensure
		return h.State.ValidateEnsure(e.GetInstall(), e.GetRemove(), e.GetTimeoutSeconds())
	}
	return errors.New("package state action without operation")
}

// Execute implements actions.Handler.
func (h PackageStateHandler) Execute(ctx context.Context, env *agentv1.ActionEnvelope, progress actions.ProgressFunc) (*agentv1.ActionResult, error) {
	if h.State == nil {
		return nil, errors.New("package state handler is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch op := env.GetPackageState().GetOp().(type) {
	case *agentv1.PackageStateAction_Query_:
		v, err := h.State.Query(ctx, op.Query.GetNames())
		if err != nil {
			return nil, err
		}
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_PackageStates{PackageStates: &agentv1.PackageStates{
			InstalledVersions: v, Manager: h.State.ManagerName(),
		}}}, nil
	case *agentv1.PackageStateAction_Ensure_:
		return h.ensure(ctx, op.Ensure, progress)
	}
	return nil, errors.New("package state action without operation")
}

func (h PackageStateHandler) ensure(ctx context.Context, e *agentv1.PackageStateAction_Ensure, progress actions.ProgressFunc) (*agentv1.ActionResult, error) {
	interval := pkgmgr.DefaultConfig().ProgressInterval()
	if h.Cfg.ProgressIntervalMS > 0 && int64(h.Cfg.ProgressIntervalMS) <= int64(math.MaxInt64/time.Millisecond) {
		interval = h.Cfg.ProgressInterval()
	}
	emit := func(msg string) {
		if progress != nil {
			progress(msg, 0)
		}
	}
	b := pkgmgr.NewLineBatcher(interval, progressMaxBytes, emit)
	defer b.Close()
	rep, err := h.State.Ensure(ctx, e.GetInstall(), e.GetRemove(), e.GetTimeoutSeconds(), b.Add)
	b.Close()
	if rep == nil {
		if err == nil {
			return nil, errors.New("package state ensure returned empty report")
		}
		return nil, err
	}
	if err != nil && ctx.Err() != nil {
		// Canceled by the panel: the dispatcher reports CANCELED.
		return nil, err
	}
	tail := rep.LogTail
	if len(tail) > pkgmgr.MaxLogTail {
		start := len(tail) - pkgmgr.MaxLogTail
		for start < len(tail) && !utf8.RuneStart(tail[start]) {
			start++
		}
		tail = tail[start:]
	}
	p := &agentv1.UpgradeReport{
		Upgraded: rep.Upgraded, Failed: rep.Failed, LogTail: tail,
		RebootRequired: rep.RebootRequired, ExitCode: clampInt32(rep.ExitCode),
	}
	if err != nil {
		p.Error = err.Error()
	}
	return &agentv1.ActionResult{Result: &agentv1.ActionResult_UpgradeReport{UpgradeReport: p}}, nil
}

func clampInt32(n int) int32 {
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	if n < math.MinInt32 {
		return math.MinInt32
	}
	return int32(n)
}
