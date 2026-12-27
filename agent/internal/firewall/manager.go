package firewall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/conngen"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/fsutil"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Errors of the rollback guard.
var (
	ErrPending         = errors.New("another firewall change is waiting for confirmation; confirm or roll it back first")
	ErrNoPending       = errors.New("no firewall change is waiting for confirmation")
	ErrUnknownApply    = errors.New("apply_id does not match the pending firewall change")
	ErrStaleConnection = errors.New("confirmation must arrive over a connection established after the change")
)

// RefusedError is returned by Apply when the ruleset would certainly block
// the connection to the panel and force is not set.
type RefusedError struct {
	Warnings []*agentv1.FirewallWarning
}

func (e *RefusedError) Error() string {
	msg := "ruleset refused (set force to apply anyway)"
	for _, w := range e.Warnings {
		if w.GetBlocking() {
			msg += ": " + w.GetMessage()
		}
	}
	return msg
}

// Clock abstracts time for the rollback timer (tests use a fake clock).
type Clock interface {
	Now() time.Time
	AfterFunc(d time.Duration, f func()) Timer
}

// Timer is a stoppable timer.
type Timer interface {
	Stop() bool
}

type realClock struct{}

func (realClock) Now() time.Time                            { return time.Now() }
func (realClock) AfterFunc(d time.Duration, f func()) Timer { return time.AfterFunc(d, f) }

// Fallback schedules an out-of-process rollback (systemd timer) in case the
// agent hangs or dies while a change is pending.
type Fallback interface {
	Schedule(ctx context.Context, applyID string, after time.Duration) error
	Cancel(ctx context.Context, applyID string) error
}

// Event kinds reported through Options.OnEvent (AgentMessage.event).
const (
	EventRollback       = "firewall_rollback"
	EventRollbackFailed = "firewall_rollback_failed"
	EventConfirmed      = "firewall_confirmed"
)

// Rollback reasons (event attribute "reason").
const (
	ReasonTimeout   = "timeout"
	ReasonRequested = "requested"
	ReasonRestart   = "agent_restart"
	ReasonFallback  = "fallback_timer"
	ReasonFailed    = "apply_failed"
)

// RetryInterval is the delay before a failed automatic restore is retried.
const RetryInterval = 15 * time.Second

// Options configures a Manager.
type Options struct {
	Backend Backend
	Config  Config
	// StateDir is the agent state directory; the manager uses
	// <StateDir>/firewall (pending.json, applied.json, lock, work files).
	StateDir string
	// Generations is the control connection counter shared with the
	// connection code (see package conngen). Required.
	Generations *conngen.Counter
	// Env returns the environment for the safety analysis; nil analyses
	// with an empty environment (SSH port 22 only).
	Env func(ctx context.Context) Environment
	// Fallback schedules the out-of-process rollback; nil disables it.
	Fallback Fallback
	// OnEvent reports rollback events to the panel; may be nil.
	OnEvent func(kind, message string, attrs map[string]string)
	// RequestReconnect, if set, is called ReconnectDelaySeconds after an
	// apply; it should close the current control session so that the agent
	// reconnects and the confirmation can arrive over a new connection.
	RequestReconnect func()
	// Clock defaults to the real clock.
	Clock  Clock
	Logger *slog.Logger
}

// Manager applies rulesets with an automatic rollback (SECURITY.md 4.3).
type Manager struct {
	opts  Options
	dir   string
	clock Clock
	log   *slog.Logger

	mu      sync.Mutex
	pending *pendingState
	timer   Timer
	closed  bool
}

// pendingState is persisted in pending.json while a change awaits
// confirmation; it survives agent restarts.
type pendingState struct {
	ApplyID   string    `json:"apply_id"`
	AppliedAt time.Time `json:"applied_at"`
	Deadline  time.Time `json:"deadline"`
	// Generation is the newest connection generation when the change was
	// in effect; only later connections may confirm.
	Generation uint64    `json:"generation"`
	Snapshot   *Snapshot `json:"snapshot"`
	// Previous is the applied ruleset before this change (protojson).
	Previous json.RawMessage `json:"previous,omitempty"`
}

// WorkDir returns the firewall directory inside the agent state directory.
func WorkDir(stateDir string) string { return filepath.Join(stateDir, "firewall") }

// NewManager creates a manager. Call Start once at agent start.
func NewManager(o Options) (*Manager, error) {
	if o.Backend == nil || o.Generations == nil || o.StateDir == "" {
		return nil, errors.New("firewall: Backend, Generations and StateDir are required")
	}
	if err := o.Config.Validate(); err != nil {
		return nil, err
	}
	dir := WorkDir(o.StateDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("firewall: %w", err)
	}
	m := &Manager{opts: o, dir: dir, clock: o.Clock, log: o.Logger}
	if m.clock == nil {
		m.clock = realClock{}
	}
	if m.log == nil {
		m.log = slog.Default()
	}
	return m, nil
}

func (m *Manager) pendingPath() string { return filepath.Join(m.dir, "pending.json") }
func (m *Manager) appliedPath() string { return filepath.Join(m.dir, "applied.json") }

// lockFile serializes changes between the agent and the fallback command.
func (m *Manager) lockFile() (func(), error) {
	f, err := os.OpenFile(filepath.Join(m.dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

func (m *Manager) loadPending() (*pendingState, error) {
	data, err := os.ReadFile(m.pendingPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p pendingState
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("firewall: corrupt %s: %w", m.pendingPath(), err)
	}
	if p.Snapshot == nil || ValidateApplyID(p.ApplyID) != nil {
		return nil, fmt.Errorf("firewall: invalid %s", m.pendingPath())
	}
	return &p, nil
}

func (m *Manager) savePending(p *pendingState) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(m.pendingPath(), data, 0o600)
}

func (m *Manager) removePending() error {
	err := os.Remove(m.pendingPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// lastApplied returns the most recently applied ruleset (nil if none).
func (m *Manager) lastApplied() *agentv1.FirewallRuleset {
	data, err := os.ReadFile(m.appliedPath())
	if err != nil {
		return nil
	}
	rs := &agentv1.FirewallRuleset{}
	if protojson.Unmarshal(data, rs) != nil {
		return nil
	}
	return rs
}

func (m *Manager) setApplied(raw []byte) error {
	if len(raw) == 0 {
		err := os.Remove(m.appliedPath())
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return fsutil.WriteFileAtomic(m.appliedPath(), raw, 0o600)
}

func (m *Manager) event(kind, msg string, attrs map[string]string) {
	if m.opts.OnEvent != nil {
		m.opts.OnEvent(kind, msg, attrs)
	}
}

// Start restores the snapshot of a change that was still pending when the
// agent stopped: the panel's confirmation can no longer be correlated with
// a connection of the old process, so the safe state is the old one.
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	unlock, err := m.lockFile()
	if err != nil {
		return err
	}
	defer unlock()
	p, err := m.loadPending()
	if err != nil || p == nil {
		return err
	}
	m.log.Warn("firewall change was pending at agent start, rolling back", "apply_id", p.ApplyID)
	m.pending = p
	if err := m.restoreLocked(ctx, p, ReasonRestart); err != nil {
		m.scheduleRetryLocked(p.ApplyID)
		return err
	}
	return nil
}

// Close stops the in-process timer (the pending state stays on disk and is
// rolled back by the fallback timer or at the next start).
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
}

func (m *Manager) env(ctx context.Context) Environment {
	if m.opts.Env == nil {
		return Environment{SSHPorts: []int{22}}
	}
	return m.opts.Env(ctx)
}

func (m *Manager) pendingProto() *agentv1.FirewallPending {
	if m.pending == nil {
		return nil
	}
	return &agentv1.FirewallPending{ApplyId: m.pending.ApplyID, RollbackDeadline: timestamppb.New(m.pending.Deadline)}
}

// Get returns the current state.
func (m *Manager) Get(ctx context.Context) (*agentv1.FirewallState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stateLocked(ctx)
}

func (m *Manager) stateLocked(ctx context.Context) (*agentv1.FirewallState, error) {
	b := m.opts.Backend
	st, err := b.Get(ctx, m.lastApplied())
	if err != nil {
		return nil, err
	}
	raw, trunc := capRaw(st.Raw, m.opts.Config.RawMaxBytes)
	return &agentv1.FirewallState{
		Backend: b.Name(), Active: st.Active, Managed: Normalize(st.Managed),
		ForeignRules: st.Foreign, Raw: raw, RawTruncated: trunc, Pending: m.pendingProto(),
	}, nil
}

// Plan renders rs, diffs it against the current managed configuration and
// runs the safety analysis.
func (m *Manager) Plan(ctx context.Context, rs *agentv1.FirewallRuleset) (*agentv1.FirewallPlanResult, error) {
	if err := ValidateRuleset(rs); err != nil {
		return nil, err
	}
	rs = Normalize(rs)
	b := m.opts.Backend
	plan, err := b.Render(rs)
	if err != nil {
		return nil, err
	}
	res := &agentv1.FirewallPlanResult{Backend: b.Name(), Rendered: plan.Text}
	m.mu.Lock()
	cur, err := b.Get(ctx, m.lastApplied())
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}
	curText := ""
	if cp, err := b.Render(Normalize(cur.Managed)); err == nil {
		curText = cp.Text
	}
	res.Diff = unifiedDiff("current", "planned", curText, plan.Text)
	ws := m.warnings(ctx, rs, cur.Active)
	res.WarningDetails = ws
	res.Warnings = WarningTexts(ws)
	res.Blocked = Blocking(ws)
	return res, nil
}

func (m *Manager) warnings(ctx context.Context, rs *agentv1.FirewallRuleset, active bool) []*agentv1.FirewallWarning {
	ws := Analyze(rs, m.env(ctx), m.opts.Config.KubernetesPorts)
	if !active {
		ws = append(ws, &agentv1.FirewallWarning{
			Kind:    agentv1.FirewallWarningKind_FIREWALL_WARNING_KIND_OTHER,
			Message: fmt.Sprintf("%s is not active; the rules are stored but not enforced", m.opts.Backend.Name()),
		})
	}
	return ws
}

// Apply replaces the managed ruleset and starts the rollback timer.
func (m *Manager) Apply(ctx context.Context, req *agentv1.FirewallApply) (*agentv1.FirewallApplyResult, error) {
	if err := ValidateApply(req); err != nil {
		return nil, err
	}
	rs := Normalize(req.GetRuleset())
	b := m.opts.Backend
	if _, err := b.Render(rs); err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("firewall manager closed")
	}
	if m.pending != nil {
		return nil, ErrPending
	}
	_, active, _ := b.Detect(ctx)
	ws := m.warnings(ctx, rs, active)
	if Blocking(ws) && !req.GetForce() {
		return nil, &RefusedError{Warnings: ws}
	}

	unlock, err := m.lockFile()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if p, err := m.loadPending(); err != nil || p != nil {
		if err == nil {
			err = ErrPending
		}
		return nil, err
	}

	snap, err := b.Snapshot(ctx)
	if err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	snap.Taken = m.clock.Now()
	secs := req.GetRollbackAfterSeconds()
	if secs == 0 {
		secs = uint32(m.opts.Config.DefaultRollbackSeconds)
	}
	after := time.Duration(secs) * time.Second
	now := m.clock.Now()
	prev, _ := os.ReadFile(m.appliedPath())
	p := &pendingState{
		ApplyID: req.GetApplyId(), AppliedAt: now, Deadline: now.Add(after),
		Snapshot: snap, Previous: prev,
	}
	// Persist before changing anything, so that a crash during the apply
	// is rolled back at the next start.
	if err := m.savePending(p); err != nil {
		return nil, fmt.Errorf("save rollback state: %w", err)
	}
	if m.opts.Fallback != nil && m.opts.Config.FallbackTimer {
		grace := time.Duration(m.opts.Config.FallbackGraceSeconds) * time.Second
		if err := m.opts.Fallback.Schedule(ctx, p.ApplyID, after+grace); err != nil {
			m.log.Warn("firewall fallback rollback timer not available", "err", err)
			ws = append(ws, &agentv1.FirewallWarning{
				Kind:    agentv1.FirewallWarningKind_FIREWALL_WARNING_KIND_OTHER,
				Message: "fallback rollback timer (systemd-run) not available; rollback relies on the running agent: " + err.Error(),
			})
		}
	}

	if err := b.Apply(ctx, rs); err != nil {
		m.pending = p
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.rollbackTimeout())
		defer cancel()
		if rerr := m.restoreLocked(rollbackCtx, p, ReasonFailed); rerr != nil {
			m.scheduleRetryLocked(p.ApplyID)
			return nil, fmt.Errorf("apply failed: %w; restoring the previous state failed too: %w", err, rerr)
		}
		return nil, fmt.Errorf("apply failed, previous state restored: %w", err)
	}

	// Only connections established from now on prove the panel is reachable.
	p.Generation = m.opts.Generations.Current()
	if err := m.savePending(p); err != nil {
		m.log.Error("firewall: save rollback state", "err", err)
	}
	if raw, err := protojson.Marshal(rs); err == nil {
		if err := m.setApplied(raw); err != nil {
			m.log.Error("firewall: save applied ruleset", "err", err)
		}
	}
	m.pending = p
	id := p.ApplyID
	m.timer = m.clock.AfterFunc(p.Deadline.Sub(m.clock.Now()), func() { m.expire(id) })
	if m.opts.RequestReconnect != nil {
		m.clock.AfterFunc(time.Duration(m.opts.Config.ReconnectDelaySeconds)*time.Second, m.opts.RequestReconnect)
	}
	m.log.Info("firewall ruleset applied, waiting for confirmation", "apply_id", id, "deadline", p.Deadline, "rules", len(rs.GetRules()))
	return &agentv1.FirewallApplyResult{
		ApplyId: id, RollbackDeadline: timestamppb.New(p.Deadline),
		Warnings: WarningTexts(ws), WarningDetails: ws, Backend: b.Name(),
	}, nil
}

// Confirm makes the pending change permanent. The context must carry the
// generation of the connection the confirmation arrived over
// (conngen.WithGeneration); it must be newer than the change.
func (m *Manager) Confirm(ctx context.Context, applyID string) (*agentv1.FirewallState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.pending
	if p == nil {
		return nil, ErrNoPending
	}
	if p.ApplyID != applyID {
		return nil, ErrUnknownApply
	}
	gen, ok := conngen.FromContext(ctx)
	if !ok || gen <= p.Generation {
		return nil, ErrStaleConnection
	}
	unlock, err := m.lockFile()
	if err != nil {
		return nil, err
	}
	disk, err := m.loadPending()
	if err != nil || disk == nil || disk.ApplyID != applyID {
		unlock()
		// Rolled back by the fallback command in the meantime.
		m.clearLocked()
		return nil, ErrNoPending
	}
	if err := m.removePending(); err != nil {
		unlock()
		return nil, err
	}
	unlock()
	m.clearLocked()
	if m.opts.Fallback != nil {
		if err := m.opts.Fallback.Cancel(ctx, applyID); err != nil {
			m.log.Warn("firewall: cancel fallback timer", "apply_id", applyID, "err", err)
		}
	}
	m.log.Info("firewall change confirmed", "apply_id", applyID, "connection", gen)
	m.event(EventConfirmed, "firewall change confirmed", map[string]string{"apply_id": applyID})
	return m.stateLocked(ctx)
}

// Rollback restores the snapshot of the pending change immediately.
func (m *Manager) Rollback(ctx context.Context, applyID string) (*agentv1.FirewallState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.pending
	if p == nil {
		return nil, ErrNoPending
	}
	if p.ApplyID != applyID {
		return nil, ErrUnknownApply
	}
	unlock, err := m.lockFile()
	if err != nil {
		return nil, err
	}
	err = m.restoreLocked(ctx, p, ReasonRequested)
	unlock()
	if err != nil {
		return nil, err
	}
	return m.stateLocked(ctx)
}

func (m *Manager) clearLocked() {
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	m.pending = nil
}

// expire is the in-process rollback timer.
func (m *Manager) expire(applyID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.pending == nil || m.pending.ApplyID != applyID {
		return
	}
	m.timer = nil
	ctx := context.Background()
	unlock, err := m.lockFile()
	if err != nil {
		m.log.Error("firewall rollback: lock", "err", err)
		m.scheduleRetryLocked(applyID)
		return
	}
	defer unlock()
	if err := m.restoreLocked(ctx, m.pending, ReasonTimeout); err != nil {
		m.scheduleRetryLocked(applyID)
	}
}

func (m *Manager) scheduleRetryLocked(applyID string) {
	if m.closed {
		return
	}
	m.timer = m.clock.AfterFunc(RetryInterval, func() { m.expire(applyID) })
}

// restoreLocked restores p's snapshot. Callers hold m.mu and the file lock.
// If the pending file no longer exists (restored by the fallback command),
// only the in-memory state is cleared.
func (m *Manager) restoreLocked(ctx context.Context, p *pendingState, reason string) error {
	disk, err := m.loadPending()
	if err == nil && (disk == nil || disk.ApplyID != p.ApplyID) {
		m.clearLocked()
		return nil
	}
	attrs := map[string]string{"apply_id": p.ApplyID, "reason": reason, "backend": m.opts.Backend.Name()}
	if p.Snapshot.Backend != m.opts.Backend.Name() {
		err = fmt.Errorf("snapshot was taken with backend %s, current backend is %s", p.Snapshot.Backend, m.opts.Backend.Name())
	} else {
		err = m.opts.Backend.Restore(ctx, p.Snapshot)
	}
	if err != nil {
		m.log.Error("firewall rollback failed", "apply_id", p.ApplyID, "reason", reason, "err", err)
		attrs["error"] = err.Error()
		m.event(EventRollbackFailed, "firewall rollback failed: "+err.Error(), attrs)
		return fmt.Errorf("rollback: %w", err)
	}
	if err := m.setApplied(p.Previous); err != nil {
		m.log.Error("firewall: restore applied ruleset", "err", err)
	}
	if err := m.removePending(); err != nil {
		m.log.Error("firewall: remove rollback state", "err", err)
	}
	m.clearLocked()
	if m.opts.Fallback != nil {
		if err := m.opts.Fallback.Cancel(ctx, p.ApplyID); err != nil {
			m.log.Warn("firewall: cancel fallback timer", "apply_id", p.ApplyID, "err", err)
		}
	}
	m.log.Warn("firewall change rolled back", "apply_id", p.ApplyID, "reason", reason)
	m.event(EventRollback, "firewall change rolled back ("+reason+")", attrs)
	return nil
}

func (m *Manager) rollbackTimeout() time.Duration {
	if s := m.opts.Config.CommandTimeoutSeconds; s > 0 {
		return max(time.Duration(s)*time.Second, 30*time.Second)
	}
	return 30 * time.Second
}

// RollbackFromFallback is the "zenitdeck-agent firewall-rollback" command:
// it restores the pending change applyID if it is still pending. It
// reports whether a rollback happened.
func (m *Manager) RollbackFromFallback(ctx context.Context, applyID string) (bool, error) {
	if err := ValidateApplyID(applyID); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	unlock, err := m.lockFile()
	if err != nil {
		return false, err
	}
	defer unlock()
	p, err := m.loadPending()
	if err != nil {
		return false, err
	}
	if p == nil || p.ApplyID != applyID {
		return false, nil
	}
	m.pending = p
	if err := m.restoreLocked(ctx, p, ReasonFallback); err != nil {
		return false, err
	}
	return true, nil
}
