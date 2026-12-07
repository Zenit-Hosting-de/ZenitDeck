package firewall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"
)

// FallbackUnitPrefix is the prefix of the transient systemd units.
const FallbackUnitPrefix = "zenitdeck-fw-rollback-"

// RollbackCommand is the agent subcommand run by the fallback timer:
//
//	zenitdeck-agent firewall-rollback --config <path> --state-dir <dir> --apply-id <id>
const RollbackCommand = "firewall-rollback"

// SystemdFallback schedules the rollback as a transient systemd timer
// ("systemd-run --on-active=..."), which runs independently of the agent
// process: if the agent hangs or crashed, the timer still restores the
// snapshot. The in-process timer normally wins (the fallback fires
// Config.FallbackGraceSeconds later) and the command is then a no-op.
type SystemdFallback struct {
	sys *pkgmgr.System
	// AgentBinary is the absolute path of zenitdeck-agent.
	AgentBinary string
	ConfigPath  string
	StateDir    string
}

// NewSystemdFallback returns a fallback using systemd-run, or an error if
// systemd-run is not installed. agentBinary "" uses the running executable.
func NewSystemdFallback(sys *pkgmgr.System, agentBinary, configPath, stateDir string) (*SystemdFallback, error) {
	if sys == nil {
		sys = pkgmgr.HostSystem()
	}
	if !sys.Has("systemd-run") {
		return nil, &pkgmgr.MissingProgramError{Name: "systemd-run"}
	}
	if agentBinary == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		agentBinary = exe
	}
	for _, p := range []string{agentBinary, configPath, stateDir} {
		if !filepath.IsAbs(p) || strings.ContainsAny(p, "\n\x00") {
			return nil, fmt.Errorf("firewall fallback: %q must be an absolute path", p)
		}
	}
	return &SystemdFallback{sys: sys, AgentBinary: agentBinary, ConfigPath: configPath, StateDir: stateDir}, nil
}

// Args returns the systemd-run arguments (exported for tests and docs).
func (f *SystemdFallback) Args(applyID string, after time.Duration) []string {
	secs := int((after + time.Second - 1) / time.Second)
	return []string{
		"--unit=" + FallbackUnitPrefix + applyID,
		"--description=ZenitDeck firewall rollback " + applyID,
		fmt.Sprintf("--on-active=%ds", secs),
		"--timer-property=AccuracySec=1s",
		"--",
		f.AgentBinary, RollbackCommand,
		"--config", f.ConfigPath, "--state-dir", f.StateDir, "--apply-id", applyID,
	}
}

func (f *SystemdFallback) run(ctx context.Context, name string, args ...string) (pkgmgr.Result, error) {
	p, ok := f.sys.LookPath(name)
	if !ok {
		return pkgmgr.Result{}, &pkgmgr.MissingProgramError{Name: name}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return f.sys.Runner.Run(ctx, pkgmgr.Command{Path: p, Args: args})
}

// Schedule implements Fallback.
func (f *SystemdFallback) Schedule(ctx context.Context, applyID string, after time.Duration) error {
	if err := ValidateApplyID(applyID); err != nil {
		return err
	}
	res, err := f.run(ctx, "systemd-run", f.Args(applyID, after)...)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("systemd-run: exit code %d: %s", res.ExitCode, firstLine(res.Stderr+res.Stdout))
	}
	return nil
}

// Cancel implements Fallback. A unit that no longer exists is not an error.
func (f *SystemdFallback) Cancel(ctx context.Context, applyID string) error {
	if err := ValidateApplyID(applyID); err != nil {
		return err
	}
	res, err := f.run(ctx, "systemctl", "stop", FallbackUnitPrefix+applyID+".timer")
	if err != nil {
		return err
	}
	if res.ExitCode != 0 && !strings.Contains(res.Stderr, "not loaded") {
		return errors.New("systemctl stop: " + firstLine(res.Stderr+res.Stdout))
	}
	return nil
}
