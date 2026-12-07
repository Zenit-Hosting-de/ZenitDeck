package firewall

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/conngen"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"
)

// RunRollbackCLI implements "zenitdeck-agent firewall-rollback --apply-id
// <id>", started by the fallback systemd timer (SystemdFallback). It
// restores the snapshot of the change applyID if that change is still
// pending, using the backend the snapshot was taken with. It is a no-op if
// the change was confirmed or rolled back already. sys nil uses the host.
func RunRollbackCLI(ctx context.Context, cfg Config, sys *pkgmgr.System, stateDir, applyID string, log *slog.Logger) (bool, error) {
	if err := ValidateApplyID(applyID); err != nil {
		return false, err
	}
	if log == nil {
		log = slog.Default()
	}
	data, err := os.ReadFile(filepath.Join(WorkDir(stateDir), "pending.json"))
	if errors.Is(err, os.ErrNotExist) {
		log.Info("no firewall change pending, nothing to roll back", "apply_id", applyID)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var p pendingState
	if err := json.Unmarshal(data, &p); err != nil || p.Snapshot == nil {
		return false, errors.New("firewall: corrupt pending state")
	}
	if p.ApplyID != applyID {
		log.Info("pending firewall change has another apply id, nothing to do", "apply_id", applyID, "pending", p.ApplyID)
		return false, nil
	}
	switch p.Snapshot.Backend {
	case BackendNftables, BackendUFW, BackendFirewalld:
		cfg.Backend = p.Snapshot.Backend
	default:
		return false, errors.New("firewall: unknown backend in pending state")
	}
	b, err := New(ctx, cfg, sys, WorkDir(stateDir))
	if err != nil {
		return false, err
	}
	m, err := NewManager(Options{Backend: b, Config: cfg, StateDir: stateDir, Generations: &conngen.Counter{}, Logger: log})
	if err != nil {
		return false, err
	}
	return m.RollbackFromFallback(ctx, applyID)
}
