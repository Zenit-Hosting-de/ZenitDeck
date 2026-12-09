package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/fsutil"
)

// The rollback timer is a pair of persistent units in unitDir
// (zenitdeck-agent-rollback-<id>.timer, enabled in timers.target, and the
// oneshot .service it starts), not a transient systemd-run unit: transient
// units are lost on a reboot, and a new binary that crashes right away can
// never re-arm them, so a reboot inside the confirmation window would leave
// the host without a working agent. The timer uses OnActiveSec, so after a
// reboot the new binary gets the full confirmation window again.
//
// When the unit files cannot be written (read-only /etc) the agent falls
// back to a transient timer (systemd-run, RollbackArgs).

// unitDir holds the persistent rollback units (a variable for tests).
var unitDir = "/etc/systemd/system"

func rollbackUnitName(id string) string { return RollbackUnitPrefix + id }

func rollbackUnitPaths(id string) (timer, service string) {
	base := filepath.Join(unitDir, rollbackUnitName(id))
	return base + ".timer", base + ".service"
}

// rollbackWantsLink is the symlink "systemctl enable" creates for the timer.
func rollbackWantsLink(id string) string {
	return filepath.Join(unitDir, "timers.target.wants", rollbackUnitName(id)+".timer")
}

// systemdQuote quotes one ExecStart argument (systemd.service(5) "Command
// lines"): double quotes with backslash escapes, "%" and "$" doubled.
func systemdQuote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`, `$`, `$$`)
	return `"` + r.Replace(s) + `"`
}

// RollbackUnits returns the contents of the rollback timer and service of
// update st that fire after the given time (rounded up to seconds).
func RollbackUnits(st State, stateDir string, after time.Duration) (timer, service string) {
	secs := int((after + time.Second - 1) / time.Second)
	desc := "ZenitDeck agent self-update rollback " + st.ID
	args := []string{st.Backup, RollbackCommand, "--state-dir", stateDir, "--id", st.ID}
	for i, a := range args {
		args[i] = systemdQuote(a)
	}
	timer = fmt.Sprintf(`# Written by zenitdeck-agent (self-update %s); removed after confirmation or rollback.
[Unit]
Description=%s

[Timer]
OnActiveSec=%ds
AccuracySec=1s

[Install]
WantedBy=timers.target
`, st.ID, desc, secs)
	service = fmt.Sprintf(`# Written by zenitdeck-agent (self-update %s); removed after confirmation or rollback.
[Unit]
Description=%s

[Service]
Type=oneshot
ExecStart=%s
`, st.ID, desc, strings.Join(args, " "))
	return timer, service
}

func validUnitInput(st State, stateDir string) error {
	for _, s := range []string{st.Backup, stateDir} {
		if !filepath.IsAbs(s) || strings.ContainsAny(s, "\n\r\x00") {
			return fmt.Errorf("unsuitable path %q for a unit file", s)
		}
	}
	if !ValidID(st.ID) {
		return fmt.Errorf("invalid update id %q", st.ID)
	}
	return nil
}

// armRollbackTimer (re)arms the rollback of update st after the given time:
// persistent units, or a transient timer when they cannot be written.
func armRollbackTimer(ctx context.Context, run RunFunc, st State, stateDir string, after time.Duration, log *slog.Logger) error {
	ctx, cancel := context.WithTimeout(ctx, 2*commandTimeout)
	defer cancel()
	err := armPersistent(ctx, run, st, stateDir, after)
	if err == nil {
		return nil
	}
	// Clean up even when ctx was canceled (agent shutting down): a unit
	// left enabled would start again at every boot.
	cleanup := context.WithoutCancel(ctx)
	if ctx.Err() != nil {
		disarm(cleanup, run, st.ID, log)
		return err
	}
	log.Warn("persistent self-update rollback timer not possible; using a transient timer (lost on reboot)",
		"id", st.ID, "err", err)
	// A failed enable/restart may have left a unit of that name loaded.
	disarm(cleanup, run, st.ID, log)
	_, err = run(ctx, "systemd-run", RollbackArgs(st, stateDir, after)...)
	return err
}

func armPersistent(ctx context.Context, run RunFunc, st State, stateDir string, after time.Duration) error {
	if err := validUnitInput(st, stateDir); err != nil {
		return err
	}
	timerPath, servicePath := rollbackUnitPaths(st.ID)
	timer, service := RollbackUnits(st, stateDir, after)
	if err := fsutil.WriteFileAtomic(servicePath, []byte(service), 0o644); err != nil {
		return err
	}
	if err := fsutil.WriteFileAtomic(timerPath, []byte(timer), 0o644); err != nil {
		return err
	}
	if _, err := run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	// enable: started again at boot (timers.target). restart: a re-armed
	// timer starts counting anew.
	if _, err := run(ctx, "systemctl", "enable", rollbackUnitName(st.ID)+".timer"); err != nil {
		return err
	}
	_, err := run(ctx, "systemctl", "restart", rollbackUnitName(st.ID)+".timer")
	return err
}

// disarm stops the rollback timer of update id and removes its units.
func disarm(ctx context.Context, run RunFunc, id string, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, 2*commandTimeout)
	defer cancel()
	if _, err := run(ctx, "systemctl", "stop", rollbackUnitName(id)+".timer"); err != nil {
		log.Warn("stop the self-update rollback timer", "id", id, "err", err)
	}
	removeUnitFiles(ctx, run, id, log)
}

// removeUnitFiles disables and deletes the persistent units of update id
// (no-op when there are none, e.g. a transient timer).
func removeUnitFiles(ctx context.Context, run RunFunc, id string, log *slog.Logger) {
	timerPath, servicePath := rollbackUnitPaths(id)
	link := rollbackWantsLink(id)
	exists := func(p string) bool { _, err := os.Lstat(p); return err == nil }
	if !exists(timerPath) && !exists(servicePath) && !exists(link) {
		return
	}
	if exists(timerPath) {
		if _, err := run(ctx, "systemctl", "disable", rollbackUnitName(id)+".timer"); err != nil {
			log.Warn("disable the self-update rollback timer", "id", id, "err", err)
		}
	}
	// The enable symlink is removed directly as well: "disable" fails once
	// the unit file is gone (e.g. an interrupted earlier cleanup).
	for _, p := range []string{link, timerPath, servicePath} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Warn("remove self-update rollback unit", "path", p, "err", err)
		}
	}
	if _, err := run(ctx, "systemctl", "daemon-reload"); err != nil {
		log.Warn("systemctl daemon-reload", "err", err)
	}
}

// removeStaleUnits removes rollback units of updates other than keep (left
// behind e.g. when a binary without persistent timers confirmed the update).
func removeStaleUnits(ctx context.Context, run RunFunc, keep string, log *slog.Logger) {
	seen := map[string]bool{}
	for _, dir := range []string{unitDir, filepath.Join(unitDir, "timers.target.wants")} {
		matches, err := filepath.Glob(filepath.Join(dir, RollbackUnitPrefix+"*.timer"))
		if err != nil {
			continue
		}
		for _, m := range matches {
			id := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(m), RollbackUnitPrefix), ".timer")
			if !ValidID(id) || id == keep || seen[id] {
				continue
			}
			seen[id] = true
			log.Info("removing a stale self-update rollback timer", "id", id)
			disarm(ctx, run, id, log)
		}
	}
}
