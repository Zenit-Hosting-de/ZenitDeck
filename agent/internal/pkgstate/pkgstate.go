// Package pkgstate queries and enforces the installed / absent state of
// operating system packages (PackageStateAction), used by the shared
// configuration of logical clusters ("packages" drift item).
//
// It reuses the package manager detection, the command runner (systemd-run
// isolation for changes) and the operation Guard of internal/pkgmgr: Ensure
// shares the Guard with the "packages" action, so installing never runs
// concurrently with an upgrade (ErrBusy) or after a reboot was scheduled.
// Query is read-only (dpkg-query, rpm -q, pacman -Q) and not serialized.
package pkgstate

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"
)

// Service implements the package state operations.
type Service struct {
	// Backend is nil if the host has no supported package manager.
	Backend pkgmgr.StateBackend
	// Guard serializes changes with the other package operations; nil
	// creates a private guard.
	Guard *pkgmgr.Guard
	// RebootStatus, if set, fills Report.RebootRequired after Ensure.
	RebootStatus func(ctx context.Context) (*pkgmgr.RebootInfo, error)
	Cfg          pkgmgr.Config
	// Now returns the current time; nil uses time.Now.
	Now func() time.Time

	privateGuard pkgmgr.Guard
}

// New detects the backend (cfg.Manager) on sys. guard should be the Guard
// of the "packages" handler (packages.Handler.Rebooter.Guard); m is that
// handler's Manager (for the reboot status, may be nil).
func New(cfg pkgmgr.Config, sys *pkgmgr.System, guard *pkgmgr.Guard, m pkgmgr.Manager) (*Service, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if sys == nil {
		var err error
		if sys, err = pkgmgr.HostSystemFor(cfg); err != nil {
			return nil, err
		}
	}
	if guard == nil {
		guard = &pkgmgr.Guard{}
	}
	s := &Service{Guard: guard, Cfg: cfg}
	if m != nil {
		s.RebootStatus = m.RebootStatus
	}
	name, err := pkgmgr.DetectName(sys, cfg.Manager)
	if err != nil {
		return nil, err
	}
	if name != "" {
		if s.Backend, err = pkgmgr.NewStateBackend(name, sys, cfg); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// ManagerName returns the backend name ("" if none).
func (s *Service) ManagerName() string {
	if s == nil || s.Backend == nil {
		return ""
	}
	return s.Backend.Name()
}

func (s *Service) guard() *pkgmgr.Guard {
	if s.Guard != nil {
		return s.Guard
	}
	return &s.privateGuard
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// ValidateQuery checks the names of a query.
func (s *Service) ValidateQuery(names []string) error {
	if s == nil || s.Backend == nil {
		return pkgmgr.ErrNoManager
	}
	return pkgmgr.ValidateStateNames(s.Backend.Name(), names)
}

// ValidateEnsure checks an Ensure request without side effects.
func (s *Service) ValidateEnsure(install, remove []string, timeoutSeconds uint32) error {
	if s == nil || s.Backend == nil {
		return pkgmgr.ErrNoManager
	}
	if len(install) == 0 && len(remove) == 0 {
		return errors.New("nothing to install or remove")
	}
	if len(install)+len(remove) > pkgmgr.MaxNames {
		return fmt.Errorf("too many package names (%d > %d)", len(install)+len(remove), pkgmgr.MaxNames)
	}
	seen := map[string]bool{}
	for _, list := range [][]string{install, remove} {
		if len(list) == 0 {
			continue
		}
		if err := pkgmgr.ValidateStateNames(s.Backend.Name(), list); err != nil {
			return err
		}
		for _, n := range list {
			base := n
			for i := 0; i < len(n); i++ {
				if n[i] == ':' {
					base = n[:i]
					break
				}
			}
			if seen[base] {
				return fmt.Errorf("package %q is listed more than once", n)
			}
			seen[base] = true
		}
	}
	if s.Cfg.MaxExecTimeoutMinutes <= 0 || int64(s.Cfg.MaxExecTimeoutMinutes) > int64(math.MaxInt64/time.Minute) {
		return errors.New("invalid max_exec_timeout_minutes configuration")
	}
	if limit := int64(s.Cfg.MaxExecTimeoutMinutes) * 60; int64(timeoutSeconds) > limit {
		return fmt.Errorf("timeout_seconds exceeds the local maximum of %d", limit)
	}
	return nil
}

// Query returns name -> installed version ("" = absent).
func (s *Service) Query(ctx context.Context, names []string) (map[string]string, error) {
	if err := s.ValidateQuery(names); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, s.Cfg.QueryTimeout())
	defer cancel()
	return s.Backend.Installed(ctx, names)
}

// Ensure installs and removes packages (see pkgmgr.EnsureState). The
// execution timeout is timeoutSeconds (0 = packages.exec_timeout_minutes,
// capped at packages.max_exec_timeout_minutes).
func (s *Service) Ensure(ctx context.Context, install, remove []string, timeoutSeconds uint32, progress func(string)) (*pkgmgr.Report, error) {
	if err := s.ValidateEnsure(install, remove, timeoutSeconds); err != nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g := s.guard()
	if err := g.TryAcquire("ensure"); err != nil {
		return nil, err
	}
	defer g.Release()
	if g.RebootPending(s.now()) {
		return nil, pkgmgr.ErrRebootScheduled
	}
	parentCtx := ctx
	timeout := s.Cfg.ExecTimeout(timeoutSeconds)
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()
	rep, err := pkgmgr.EnsureState(ctx, s.Backend, install, remove, progress)
	if rep != nil && s.RebootStatus != nil && ctx.Err() == nil {
		if ri, rerr := s.RebootStatus(ctx); rerr == nil && ri != nil {
			rep.RebootRequired = ri.Required
		}
	}
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		if parentErr := parentCtx.Err(); errors.Is(parentErr, context.DeadlineExceeded) {
			return rep, fmt.Errorf("package state change timed out: %w", parentErr)
		}
		return rep, fmt.Errorf("package state change timed out after %s: %w", timeout, ctx.Err())
	}
	return rep, err
}
