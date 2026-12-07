// Package packages implements the "packages" action (PackageAction) on top
// of internal/pkgmgr.
//
// Policy: every operation requires the local capability "packages"
// (config.CapabilityPackages) - the Handler interface has one capability per
// action kind, so read-only operations (list, reboot status) are gated as
// well (fail closed).
//
// Timeouts: the envelope's expires_at only limits when the action may be
// accepted (max. 10 min). Execution is bounded separately: upgrades by
// Upgrade.timeout_seconds (0 = packages.exec_timeout_minutes, default 60 min,
// capped at packages.max_exec_timeout_minutes); all other operations by
// packages.query_timeout_minutes. A panel Cancel cancels the context; the
// package manager gets SIGTERM and pkgmgr.KillDelay to finish.
//
// Concurrency: only one package operation runs at a time; others fail with
// an error containing "busy". A reboot cannot be scheduled while an upgrade
// runs, and upgrades are refused while a reboot is pending.
//
// Reboot: the handler only schedules the reboot (systemd-run timer or
// in-process timer, see pkgmgr.Rebooter) and returns RebootInfo with
// reboot_scheduled_at immediately, so the result reaches the panel before
// the machine goes down (delay >= 5 s). Pre/post reboot hooks (Kubernetes
// cordon/drain) are the panel's job.
package packages

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Kind is the ActionEnvelope oneof field name.
const Kind = "packages"

// progressMaxBytes bounds one ActionProgress message.
const progressMaxBytes = 8 << 10

// Handler implements actions.Handler for PackageAction.
type Handler struct {
	// Manager is the (Exclusive wrapped) backend; nil if the host has no
	// supported package manager (only reboot_status and reboot work then).
	Manager pkgmgr.Manager
	// Rebooter schedules reboots.
	Rebooter *pkgmgr.Rebooter
	// Sys is used for the generic reboot check without a Manager.
	Sys *pkgmgr.System
	Cfg pkgmgr.Config
}

// New detects the package manager according to cfg and returns a ready
// handler. Detection errors (e.g. a configured manager that is not
// installed) are returned; no manager at all is not an error.
func New(cfg pkgmgr.Config, sys *pkgmgr.System) (*Handler, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if sys == nil {
		var err error
		if sys, err = pkgmgr.HostSystemFor(cfg); err != nil {
			return nil, err
		}
	}
	g := &pkgmgr.Guard{}
	h := &Handler{
		Sys:      sys,
		Cfg:      cfg,
		Rebooter: &pkgmgr.Rebooter{Sys: sys, Method: cfg.RebootMethod, Guard: g},
	}
	m, err := pkgmgr.Detect(sys, cfg)
	if err != nil {
		return nil, err
	}
	if m != nil {
		h.Manager = pkgmgr.Exclusive(m, g)
	}
	return h, nil
}

// Register registers h with the dispatcher.
func Register(d *actions.Dispatcher, h *Handler) { d.Register(Kind, h) }

// ManagerName returns the backend name for Capabilities.package_manager
// ("" if none).
func (h *Handler) ManagerName() string {
	if h == nil || h.Manager == nil {
		return ""
	}
	return h.Manager.Name()
}

// Capability implements actions.Handler.
func (*Handler) Capability() config.Capability { return config.CapabilityPackages }

// Validate implements actions.Handler.
func (h *Handler) Validate(env *agentv1.ActionEnvelope) error {
	pa := env.GetPackages()
	if pa == nil {
		return errors.New("missing package action")
	}
	switch op := pa.GetOp().(type) {
	case *agentv1.PackageAction_Refresh_, *agentv1.PackageAction_ListUpgrades_:
		return h.needManager()
	case *agentv1.PackageAction_Upgrade_:
		if err := h.needManager(); err != nil {
			return err
		}
		u := op.Upgrade
		switch u.GetMode() {
		case agentv1.PackageAction_Upgrade_MODE_ALL, agentv1.PackageAction_Upgrade_MODE_SECURITY:
			if len(u.GetNames()) > 0 {
				return errors.New("names are only allowed with MODE_NAMES")
			}
		case agentv1.PackageAction_Upgrade_MODE_NAMES:
			if err := pkgmgr.ValidateNames(u.GetNames()); err != nil {
				return err
			}
		default:
			return fmt.Errorf("invalid upgrade mode %v", u.GetMode())
		}
		if h.Manager.Name() == pkgmgr.NamePacman && u.GetMode() != agentv1.PackageAction_Upgrade_MODE_ALL {
			return fmt.Errorf("%w: Arch Linux only supports full upgrades (MODE_ALL)", pkgmgr.ErrUnsupported)
		}
		if limit := uint32(h.Cfg.MaxExecTimeoutMinutes) * 60; u.GetTimeoutSeconds() > limit {
			return fmt.Errorf("timeout_seconds exceeds the local maximum of %d", limit)
		}
		return nil
	case *agentv1.PackageAction_RebootStatus_:
		return nil
	case *agentv1.PackageAction_Reboot_:
		return pkgmgr.ValidateReboot(op.Reboot.GetDelaySeconds(), op.Reboot.GetMessage())
	default:
		return errors.New("missing package operation")
	}
}

func (h *Handler) needManager() error {
	if h.Manager == nil {
		return pkgmgr.ErrNoManager
	}
	return nil
}

// Execute implements actions.Handler.
func (h *Handler) Execute(ctx context.Context, env *agentv1.ActionEnvelope, progress actions.ProgressFunc) (*agentv1.ActionResult, error) {
	pa := env.GetPackages()
	switch op := pa.GetOp().(type) {
	case *agentv1.PackageAction_Refresh_:
		ctx, cancel := context.WithTimeout(ctx, h.Cfg.QueryTimeout())
		defer cancel()
		progress("refreshing package metadata", 0)
		if err := h.Manager.Refresh(ctx); err != nil {
			return nil, err
		}
		return h.list(ctx, false)
	case *agentv1.PackageAction_ListUpgrades_:
		ctx, cancel := context.WithTimeout(ctx, h.Cfg.QueryTimeout())
		defer cancel()
		return h.list(ctx, op.ListUpgrades.GetSecurityOnly())
	case *agentv1.PackageAction_Upgrade_:
		return h.upgrade(ctx, op.Upgrade, progress)
	case *agentv1.PackageAction_RebootStatus_:
		ctx, cancel := context.WithTimeout(ctx, h.Cfg.QueryTimeout())
		defer cancel()
		ri, err := h.rebootStatus(ctx)
		if err != nil {
			return nil, err
		}
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_RebootInfo{RebootInfo: rebootInfoProto(ri)}}, nil
	case *agentv1.PackageAction_Reboot_:
		ctx, cancel := context.WithTimeout(ctx, h.Cfg.QueryTimeout())
		defer cancel()
		ri, err := h.rebootStatus(ctx)
		if err != nil {
			ri = &pkgmgr.RebootInfo{}
		}
		delay := time.Duration(op.Reboot.GetDelaySeconds()) * time.Second
		at, err := h.Rebooter.Schedule(ctx, delay, op.Reboot.GetMessage())
		if err != nil {
			return nil, err
		}
		p := rebootInfoProto(ri)
		p.RebootScheduledAt = timestamppb.New(at)
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_RebootInfo{RebootInfo: p}}, nil
	}
	return nil, errors.New("missing package operation")
}

func (h *Handler) rebootStatus(ctx context.Context) (*pkgmgr.RebootInfo, error) {
	if h.Manager != nil {
		return h.Manager.RebootStatus(ctx)
	}
	return h.Sys.KernelStatus(), nil
}

func (h *Handler) list(ctx context.Context, securityOnly bool) (*agentv1.ActionResult, error) {
	ul, err := h.Manager.ListUpgrades(ctx, securityOnly)
	if err != nil {
		return nil, err
	}
	return &agentv1.ActionResult{Result: &agentv1.ActionResult_Upgrades{Upgrades: upgradeListProto(ul)}}, nil
}

func (h *Handler) upgrade(ctx context.Context, u *agentv1.PackageAction_Upgrade, progress actions.ProgressFunc) (*agentv1.ActionResult, error) {
	ctx, cancel := context.WithTimeout(ctx, h.Cfg.ExecTimeout(u.GetTimeoutSeconds()))
	defer cancel()
	b := pkgmgr.NewLineBatcher(h.Cfg.ProgressInterval(), progressMaxBytes, func(msg string) { progress(msg, 0) })
	rep, err := h.Manager.Upgrade(ctx, modeFromProto(u.GetMode()), u.GetNames(), u.GetAutoremove(), b.Add)
	b.Close()
	if rep == nil {
		return nil, err
	}
	if err != nil && ctx.Err() != nil {
		// Canceled or timed out: report the cancellation (dispatcher sets
		// CANCELED for a canceled parent context); a timeout is an error.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("upgrade timed out after %s", h.Cfg.ExecTimeout(u.GetTimeoutSeconds()))
		}
		return nil, err
	}
	p := reportProto(rep)
	if err != nil {
		p.Error = err.Error()
	}
	return &agentv1.ActionResult{Result: &agentv1.ActionResult_UpgradeReport{UpgradeReport: p}}, nil
}

func modeFromProto(m agentv1.PackageAction_Upgrade_Mode) pkgmgr.Mode {
	switch m {
	case agentv1.PackageAction_Upgrade_MODE_ALL:
		return pkgmgr.ModeAll
	case agentv1.PackageAction_Upgrade_MODE_SECURITY:
		return pkgmgr.ModeSecurity
	case agentv1.PackageAction_Upgrade_MODE_NAMES:
		return pkgmgr.ModeNames
	}
	return 0
}

func upgradeListProto(ul *pkgmgr.UpgradeList) *agentv1.UpgradeList {
	out := &agentv1.UpgradeList{Manager: ul.Manager, SecurityInfoAvailable: ul.SecurityInfoAvailable}
	if !ul.RefreshedAt.IsZero() {
		out.RefreshedAt = timestamppb.New(ul.RefreshedAt)
	}
	for _, u := range ul.Upgrades {
		out.Upgrades = append(out.Upgrades, &agentv1.PackageUpgrade{
			Name: u.Name, Arch: u.Arch, CurrentVersion: u.CurrentVersion, CandidateVersion: u.CandidateVersion,
			Repository: u.Repository, Security: u.Security, Severity: u.Severity,
		})
	}
	return out
}

func reportProto(r *pkgmgr.Report) *agentv1.UpgradeReport {
	tail := r.LogTail
	if len(tail) > pkgmgr.MaxLogTail {
		tail = tail[len(tail)-pkgmgr.MaxLogTail:]
	}
	return &agentv1.UpgradeReport{
		Upgraded: r.Upgraded, Failed: r.Failed, LogTail: tail,
		RebootRequired: r.RebootRequired, ExitCode: int32(r.ExitCode),
	}
}

func rebootInfoProto(ri *pkgmgr.RebootInfo) *agentv1.RebootInfo {
	return &agentv1.RebootInfo{
		Required: ri.Required, Reasons: ri.Reasons,
		RunningKernel: ri.RunningKernel, InstalledKernel: ri.InstalledKernel,
	}
}
