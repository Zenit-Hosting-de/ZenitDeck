package selfupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/fsutil"
)

// State describes an installed but unconfirmed update
// (<state-dir>/self-update.json).
type State struct {
	ID              string    `json:"id"`
	PreviousVersion string    `json:"previous_version"`
	Version         string    `json:"version"`
	Binary          string    `json:"binary"`
	Backup          string    `json:"backup"`
	Unit            string    `json:"unit"`
	SHA256          string    `json:"sha256"`
	StartedAt       time.Time `json:"started_at"`
	Deadline        time.Time `json:"deadline"`
}

// Outcome statuses.
const (
	OutcomeConfirmed  = "confirmed"
	OutcomeRolledBack = "rolled_back"
	OutcomeFailed     = "failed"
)

// Outcome is the result of the last update, kept until it was reported.
type Outcome struct {
	Status          string    `json:"status"`
	ID              string    `json:"id"`
	Version         string    `json:"version"`
	PreviousVersion string    `json:"previous_version"`
	Message         string    `json:"message"`
	Time            time.Time `json:"time"`
}

var idRe = regexp.MustCompile(`^[0-9a-f]{16}$`)

// ValidID reports whether id has the form of an update id.
func ValidID(id string) bool { return idRe.MatchString(id) }

func statePath(dir string) string   { return filepath.Join(dir, StateFile) }
func outcomePath(dir string) string { return filepath.Join(dir, OutcomeFile) }

// ReadState reads the pending update; os.ErrNotExist when there is none.
func ReadState(dir string) (State, error) {
	var st State
	b, err := os.ReadFile(statePath(dir))
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return st, fmt.Errorf("%s: %w", StateFile, err)
	}
	if !ValidID(st.ID) || !filepath.IsAbs(st.Binary) || !filepath.IsAbs(st.Backup) || !validUnit(st.Unit) {
		return st, fmt.Errorf("%s: invalid content", StateFile)
	}
	return st, nil
}

// WriteState writes the pending update atomically (mode 0600).
func WriteState(dir string, st State) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(statePath(dir), append(b, '\n'), 0o600)
}

// RemoveState removes the pending update. It returns os.ErrNotExist when
// the state was removed or claimed by the rollback already.
func RemoveState(dir string) error { return os.Remove(statePath(dir)) }

func writeOutcome(dir string, o Outcome) error {
	b, err := json.MarshalIndent(o, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(outcomePath(dir), append(b, '\n'), 0o600)
}

func readOutcome(dir string) (Outcome, error) {
	var o Outcome
	b, err := os.ReadFile(outcomePath(dir))
	if err != nil {
		return o, err
	}
	if err := json.Unmarshal(b, &o); err != nil {
		return o, fmt.Errorf("%s: %w", OutcomeFile, err)
	}
	return o, nil
}

// Rollback restores the previous binary of update id (run by the rollback
// timer from the backup binary). It reports false when there is nothing to
// do: the update was confirmed, rolled back already or is another one.
func Rollback(ctx context.Context, stateDir, id string, run RunFunc, now func() time.Time, log *slog.Logger) (bool, error) {
	if run == nil {
		run = ExecRun
	}
	if now == nil {
		now = time.Now
	}
	if !ValidID(id) {
		return false, fmt.Errorf("invalid update id %q", id)
	}
	st, err := ReadState(stateDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if st.ID != id {
		return false, nil
	}
	// Claim the update: only one of confirmation (remove) and rollback
	// (rename) can succeed.
	claimed := statePath(stateDir) + ".rollback"
	if err := os.Rename(statePath(stateDir), claimed); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	o := Outcome{Status: OutcomeRolledBack, ID: st.ID, Version: st.Version, PreviousVersion: st.PreviousVersion, Time: now().UTC(),
		Message: fmt.Sprintf("agent %s did not reconnect before %s; restored %s", st.Version, st.Deadline.Format(time.RFC3339), st.PreviousVersion)}
	// The outcome is written before the binary is restored: systemd may
	// start the restored binary (Restart=always) as soon as it is in place.
	if err := writeOutcome(stateDir, o); err != nil {
		log.Warn("record self-update outcome", "err", err)
	}
	if err := copyFile(st.Backup, st.Binary); err != nil {
		o.Status, o.Message = OutcomeFailed, "restoring the previous binary failed: "+err.Error()
		_ = writeOutcome(stateDir, o)
		return false, fmt.Errorf("restore %s from %s: %w", st.Binary, st.Backup, err)
	}
	_ = os.Remove(claimed)
	log.Warn("self-update rolled back", "id", st.ID, "version", st.Version, "restored", st.PreviousVersion)
	// This runs inside the rollback service: stop the timer and remove the
	// units (the running service finishes normally) so that nothing stays
	// loaded or starts again at boot.
	disarm(ctx, run, st.ID, log)
	rctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	if _, err := run(rctx, "systemctl", "restart", "--no-block", st.Unit); err != nil {
		return true, fmt.Errorf("restart %s: %w", st.Unit, err)
	}
	return true, nil
}

// EventFunc sends an agent event; it reports whether the event was queued.
type EventFunc func(kind, message string, attrs map[string]string) bool

// Confirmer finishes an update after the agent (re)started: it confirms the
// update once the agent is connected and reports the outcome.
type Confirmer struct {
	stateDir string
	version  string
	run      RunFunc
	now      func() time.Time
	log      *slog.Logger

	mu      sync.Mutex
	pending *State
}

// Startup inspects the update state when the agent starts. A pending update
// for another version than the running one (the new binary did not start)
// is recorded as failed and cleared.
func Startup(ctx context.Context, stateDir, version string, run RunFunc, log *slog.Logger) *Confirmer {
	if run == nil {
		run = ExecRun
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	c := &Confirmer{stateDir: stateDir, version: version, run: run, now: time.Now, log: log}
	st, err := ReadState(stateDir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		removeStaleUnits(ctx, run, "", log)
		return c
	case err != nil:
		log.Error("self-update state unreadable; removing it", "err", err)
		_ = RemoveState(stateDir)
		removeStaleUnits(ctx, run, "", log)
		return c
	}
	removeStaleUnits(ctx, run, st.ID, log)
	if st.Version == version {
		log.Info("self-update pending confirmation", "id", st.ID, "version", st.Version,
			"previous", st.PreviousVersion, "rollback_at", st.Deadline.Format(time.RFC3339))
		c.pending = &st
		if abs, err := filepath.Abs(stateDir); err == nil {
			ensureRollbackTimer(ctx, run, abs, st, time.Now(), log)
		}
		return c
	}
	if err := RemoveState(stateDir); err == nil {
		disarm(ctx, run, st.ID, log)
		o := Outcome{Status: OutcomeFailed, ID: st.ID, Version: st.Version, PreviousVersion: st.PreviousVersion, Time: time.Now().UTC(),
			Message: fmt.Sprintf("the agent restarted with version %s instead of %s", version, st.Version)}
		if err := writeOutcome(stateDir, o); err != nil {
			log.Warn("record self-update outcome", "err", err)
		}
		log.Error("self-update failed", "id", st.ID, "want", st.Version, "running", version)
	}
	return c
}

// ensureRollbackTimer re-arms the rollback timer of a pending update when it
// is not active (a transient fallback timer or one armed by an older agent
// does not survive a reboot; without it a new binary that never reconnects
// would not be rolled back). The new timer fires at the original deadline,
// but not earlier than MinConfirmTimeoutSeconds from now.
func ensureRollbackTimer(ctx context.Context, run RunFunc, stateDir string, st State, now time.Time, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, 2*commandTimeout)
	defer cancel()
	timer := rollbackUnitName(st.ID) + ".timer"
	if _, err := run(ctx, "systemctl", "is-active", "--quiet", timer); err == nil {
		return
	}
	after := max(st.Deadline.Sub(now), MinConfirmTimeoutSeconds*time.Second)
	if err := armRollbackTimer(ctx, run, st, stateDir, after, log); err != nil {
		log.Error("self-update rollback timer missing and could not be re-armed", "id", st.ID, "err", err)
		return
	}
	log.Warn("self-update rollback timer was missing (reboot?); re-armed", "id", st.ID, "after", after)
}

// Pending reports whether an update waits for confirmation.
func (c *Confirmer) Pending() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pending != nil
}

// Connected is called after every Welcome. It confirms a pending update
// (removing the state and stopping the rollback timer) and reports the
// outcome of the last update until the event was queued.
func (c *Confirmer) Connected(ctx context.Context, send EventFunc) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if st := c.pending; st != nil {
		c.pending = nil
		switch err := RemoveState(c.stateDir); {
		case err == nil:
			disarm(ctx, c.run, st.ID, c.log)
			o := Outcome{Status: OutcomeConfirmed, ID: st.ID, Version: st.Version, PreviousVersion: st.PreviousVersion,
				Time: c.now().UTC(), Message: fmt.Sprintf("agent updated from %s to %s", st.PreviousVersion, st.Version)}
			if err := writeOutcome(c.stateDir, o); err != nil {
				c.log.Warn("record self-update outcome", "err", err)
			}
			c.log.Info("self-update confirmed", "id", st.ID, "version", st.Version, "previous", st.PreviousVersion)
		case errors.Is(err, os.ErrNotExist):
			c.log.Warn("self-update was claimed by the rollback before it could be confirmed", "id", st.ID)
			return
		default:
			c.log.Error("confirm self-update", "id", st.ID, "err", err)
			c.pending = st
			return
		}
	}
	o, err := readOutcome(c.stateDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			c.log.Warn("self-update outcome unreadable; removing it", "err", err)
			_ = os.Remove(outcomePath(c.stateDir))
		}
		return
	}
	kind := map[string]string{OutcomeConfirmed: EventConfirmed, OutcomeRolledBack: EventRolledBack}[o.Status]
	if kind == "" {
		kind = EventFailed
	}
	attrs := map[string]string{"id": o.ID, "version": o.Version, "previous_version": o.PreviousVersion, "running_version": c.version}
	if send(kind, o.Message, attrs) {
		_ = os.Remove(outcomePath(c.stateDir))
	}
}
