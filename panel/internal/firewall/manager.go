package firewall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/updates"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// KindApply is the job kind of a firewall apply.
const KindApply = "firewall.apply"

// EventRolledBack is the agent event kind the panel raises (for alert rules)
// when it detects an automatic rollback.
const EventRolledBack = "firewall_rolled_back"

// agentEventRollback is the event the agent sends after an automatic rollback
// (agent/v1/firewall.proto).
const agentEventRollback = "firewall_rollback"

// unverifiedPrefix marks failed applies whose rollback could not be verified;
// Observe and HandleAgentEvent turn them into rolled_back later.
const unverifiedPrefix = "unverified: "

// ApplyState is the state of a firewall apply (firewall_applies.state).
type ApplyState string

// Apply states.
const (
	StatePlanned    ApplyState = "planned"
	StateApplied    ApplyState = "applied"
	StateConfirmed  ApplyState = "confirmed"
	StateRolledBack ApplyState = "rolled_back"
	StateFailed     ApplyState = "failed"
)

// Errors of the manager.
var (
	ErrApplyInProgress  = errors.New("another firewall change of this server is in progress")
	ErrTemplateNotFound = errors.New("firewall template not found")
	ErrNotRollbackable  = errors.New("apply cannot be rolled back")
)

// Store is the subset of *sqlc.Queries used by the manager.
type Store interface {
	GetServer(ctx context.Context, id uuid.UUID) (sqlc.Server, error)
	ListLabelsForServer(ctx context.Context, serverID uuid.UUID) ([]sqlc.ServerLabel, error)
	GetFirewallTemplateByName(ctx context.Context, name string) (sqlc.FirewallTemplate, error)
	GetFirewallApply(ctx context.Context, id uuid.UUID) (sqlc.FirewallApply, error)
	ListFirewallApplies(ctx context.Context, arg sqlc.ListFirewallAppliesParams) ([]sqlc.FirewallApply, error)
	MarkFirewallApplyApplied(ctx context.Context, arg sqlc.MarkFirewallApplyAppliedParams) (int64, error)
	SetFirewallApplyPrevious(ctx context.Context, arg sqlc.SetFirewallApplyPreviousParams) error
	FinishFirewallApply(ctx context.Context, arg sqlc.FinishFirewallApplyParams) (int64, error)
}

var _ Store = (*sqlc.Queries)(nil)

// JobQueue is the subset of *jobs.Engine used by the manager.
type JobQueue interface {
	Enqueue(ctx context.Context, db sqlc.DBTX, kind string, payload any, o jobs.EnqueueOptions) (jobs.Record, error)
	Cancel(ctx context.Context, id uuid.UUID, by string) (jobs.Record, error)
}

var _ JobQueue = (*jobs.Engine)(nil)

// JobRegistrar registers job handlers (*jobs.Engine).
type JobRegistrar interface {
	Register(kind string, h jobs.HandlerFunc, o jobs.KindOptions) error
}

// EventPublisher raises agent events for alert rules (*alerts.EventHub).
type EventPublisher interface {
	Publish(serverID uuid.UUID, ev *agentv1.Event) bool
}

// ConnectionEvents delivers agent connects/disconnects (*updates.Connections,
// fed by the gateway). Optional: without it the reconnect wait polls.
type ConnectionEvents = updates.ConnectionEvents

// NodeDetector decides whether a server is a Kubernetes node (optional; the
// default looks at Config.KubernetesNodeLabels).
type NodeDetector interface {
	IsKubernetesNode(ctx context.Context, serverID uuid.UUID) (bool, error)
}

// Deps are the dependencies of the manager.
type Deps struct {
	Store  Store
	Agent  Agent
	Jobs   JobQueue
	Conns  ConnectionEvents // optional
	Events EventPublisher   // optional
	Nodes  NodeDetector     // optional
	Log    *slog.Logger
}

// Manager implements firewall planning, the apply job and templates lookup.
type Manager struct {
	cfg Config
	d   Deps
	now func() time.Time
	// unit converts rollback_after_seconds into the panel side wait (tests
	// shorten it; the agent always gets real seconds).
	unit time.Duration
}

// NewManager validates the configuration and returns a manager.
func NewManager(cfg Config, d Deps) (*Manager, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.PanelPort == 0 {
		return nil, errors.New("firewall: panel_port is not set (use Config.WithAgentEndpoint)")
	}
	if d.Store == nil || d.Agent == nil || d.Jobs == nil {
		return nil, errors.New("firewall: Store, Agent and Jobs are required")
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return &Manager{cfg: cfg, d: d, now: time.Now, unit: time.Second}, nil
}

// Config returns the configuration.
func (m *Manager) Config() Config { return m.cfg }

// Register registers the apply job handler. The apply is not idempotent: a
// job whose panel instance died fails ("outcome unknown"); the agent rolls
// back by itself without confirmation.
func (m *Manager) Register(r JobRegistrar) error {
	timeout := m.cfg.MaxRollbackAfter.Duration + m.cfg.ApplyTimeout.Duration + m.cfg.RollbackDetectTimeout.Duration +
		2*m.cfg.ConfirmMargin.Duration + 2*m.cfg.ObserveTimeout.Duration
	return r.Register(KindApply, func(ctx context.Context, j *jobs.Job) (any, error) {
		var p applyPayload
		if err := j.Decode(&p); err != nil {
			return nil, err
		}
		return m.runApply(ctx, p, j)
	}, jobs.KindOptions{MaxAttempts: 1, Timeout: timeout, OnLeaseExpiry: jobs.LeaseFail})
}

// Normalize validates a ruleset with the configured limits.
func (m *Manager) Normalize(rs Ruleset) (Ruleset, error) { return Normalize(rs, m.cfg.Limits()) }

// ResolveTemplate returns the ruleset of a template.
func (m *Manager) ResolveTemplate(ctx context.Context, name string) (Ruleset, error) {
	if !ValidTemplateName(name) {
		return Ruleset{}, ErrTemplateNotFound
	}
	t, err := m.d.Store.GetFirewallTemplateByName(ctx, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return Ruleset{}, ErrTemplateNotFound
	}
	if err != nil {
		return Ruleset{}, err
	}
	return ParseRuleset(t.Ruleset)
}

// KubernetesNode reports whether Kubernetes ports are checked for a server.
func (m *Manager) KubernetesNode(ctx context.Context, serverID uuid.UUID) bool {
	switch m.cfg.KubernetesCheck {
	case "always":
		return true
	case "never":
		return false
	}
	if m.d.Nodes != nil {
		ok, err := m.d.Nodes.IsKubernetesNode(ctx, serverID)
		if err != nil {
			m.d.Log.Warn("kubernetes node detection", "server_id", serverID, "err", err)
		}
		return ok
	}
	labels, err := m.d.Store.ListLabelsForServer(ctx, serverID)
	if err != nil {
		m.d.Log.Warn("list server labels", "server_id", serverID, "err", err)
		return false
	}
	for _, l := range labels {
		for _, k := range m.cfg.KubernetesNodeLabels {
			if l.Key == k {
				return true
			}
		}
	}
	return false
}

// Analyze returns the panel side warnings for a ruleset on a server.
func (m *Manager) Analyze(rs Ruleset, kubernetes bool) []Warning {
	return Analyze(rs, m.cfg.analysis(kubernetes))
}

// Plan is the result of planning a ruleset for a server.
type Plan struct {
	Ruleset      Ruleset
	Hash         string
	Current      *Ruleset
	CurrentKnown bool
	CurrentHash  string
	Diff         RulesetDiff
	Warnings     []Warning
	Backend      string
	Kubernetes   bool
	ObserveError string
	Rendered     string
	NativeDiff   string
	// AgentBlocked: the agent refuses the ruleset without force.
	AgentBlocked bool
}

// Plan compares a normalized ruleset with the current state of the server and
// collects the warnings of the panel and (if connected) the agent. Agent
// errors are reported in ObserveError, not returned.
func (m *Manager) Plan(ctx context.Context, serverID uuid.UUID, rs Ruleset) Plan {
	p := Plan{Ruleset: rs, Hash: rs.Hash(), Kubernetes: m.KubernetesNode(ctx, serverID)}
	p.Warnings = m.Analyze(rs, p.Kubernetes)
	var observeErrs []string
	if !m.d.Agent.IsConnected(serverID) {
		observeErrs = append(observeErrs, ErrNotConnected.Error())
	} else {
		st, err := m.get(ctx, serverID)
		if err != nil {
			observeErrs = append(observeErrs, "read state: "+err.Error())
		} else {
			p.CurrentKnown, p.Current, p.Backend = true, st.Managed, st.Backend
			if st.Managed != nil {
				p.CurrentHash = st.Managed.Hash()
			}
		}
		octx, cancel := context.WithTimeout(ctx, m.cfg.ObserveTimeout.Duration)
		ap, err := m.d.Agent.Plan(octx, serverID, rs)
		cancel()
		if err != nil {
			observeErrs = append(observeErrs, "agent plan: "+err.Error())
		} else {
			p.Warnings = MergeWarnings(p.Warnings, ap.Warnings)
			p.Rendered, p.NativeDiff, p.AgentBlocked = ap.Rendered, ap.Diff, ap.Blocked
			if ap.Backend != "" {
				p.Backend = ap.Backend
			}
			if ap.Blocked && len(p.Warnings) == 0 {
				p.Warnings = []Warning{{Code: "agent_blocked", Kind: KindPanel, Severity: SeverityBlocked, Direction: DirectionOut,
					Protocol: ProtocolTCP, Port: uint16(m.cfg.PanelPort), RuleIndex: -1,
					Message: "the agent refuses this ruleset without force"}}
			}
		}
	}
	p.ObserveError = strings.Join(observeErrs, "; ")
	p.Diff = Diff(p.Current, rs)
	return p
}

func (m *Manager) get(ctx context.Context, serverID uuid.UUID) (State, error) {
	octx, cancel := context.WithTimeout(ctx, m.cfg.ObserveTimeout.Duration)
	defer cancel()
	return m.d.Agent.Get(octx, serverID)
}

// StartParams describes a new apply.
type StartParams struct {
	ServerID       uuid.UUID
	Ruleset        Ruleset
	Previous       *Ruleset
	TemplateName   string
	Warnings       []Warning
	RollbackAfter  time.Duration
	Force          bool
	RevertsApplyID uuid.UUID
	CreatedBy      string
	CreatedByID    uuid.UUID
}

type applyPayload struct {
	ApplyID uuid.UUID `json:"apply_id"`
	Force   bool      `json:"force,omitempty"`
}

// StartApply stores the apply and enqueues its job within tx (commit both
// together with the audit entry). ErrApplyInProgress if the server already
// has a planned/applied apply.
func (m *Manager) StartApply(ctx context.Context, tx sqlc.DBTX, p StartParams) (sqlc.FirewallApply, jobs.Record, error) {
	applyID, err := uuid.NewV7()
	if err != nil {
		return sqlc.FirewallApply{}, jobs.Record{}, err
	}
	jobID, err := uuid.NewV7()
	if err != nil {
		return sqlc.FirewallApply{}, jobs.Record{}, err
	}
	warnings := p.Warnings
	if warnings == nil {
		warnings = []Warning{}
	}
	wj, err := json.Marshal(warnings)
	if err != nil {
		return sqlc.FirewallApply{}, jobs.Record{}, err
	}
	var prev []byte
	if p.Previous != nil {
		prev = p.Previous.JSON()
	}
	if _, ok := m.d.Jobs.(jobGetter); ok {
		q := sqlc.New(tx)
		if active, err := q.GetActiveFirewallApply(ctx, p.ServerID); err == nil {
			if _, _, rerr := m.recoverApplyIfOrphaned(ctx, q, active); rerr != nil {
				return sqlc.FirewallApply{}, jobs.Record{}, fmt.Errorf("recover orphaned apply: %w", rerr)
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return sqlc.FirewallApply{}, jobs.Record{}, fmt.Errorf("check active apply: %w", err)
		}
	}
	secs := int32(p.RollbackAfter / time.Second)
	rec, err := sqlc.New(tx).InsertFirewallApply(ctx, sqlc.InsertFirewallApplyParams{
		ID: applyID, ServerID: p.ServerID, Ruleset: p.Ruleset.JSON(), RulesetHash: p.Ruleset.Hash(), PreviousRuleset: prev,
		TemplateName: stripNUL(p.TemplateName), Warnings: wj, RollbackAfterSeconds: secs,
		JobID:          uuid.NullUUID{UUID: jobID, Valid: true},
		RevertsApplyID: uuid.NullUUID{UUID: p.RevertsApplyID, Valid: p.RevertsApplyID != uuid.Nil},
		CreatedBy:      stripNUL(p.CreatedBy), CreatedByUserID: uuid.NullUUID{UUID: p.CreatedByID, Valid: p.CreatedByID != uuid.Nil},
	})
	if isActiveConflict(err) {
		return sqlc.FirewallApply{}, jobs.Record{}, ErrApplyInProgress
	}
	if err != nil {
		return sqlc.FirewallApply{}, jobs.Record{}, fmt.Errorf("insert apply: %w", err)
	}
	job, err := m.d.Jobs.Enqueue(ctx, tx, KindApply, applyPayload{ApplyID: applyID, Force: p.Force}, jobs.EnqueueOptions{
		ID: jobID, CreatedBy: p.CreatedBy, CreatedByID: p.CreatedByID, TargetKind: "server", TargetID: p.ServerID.String(),
		DedupeKey: "firewall.apply:" + p.ServerID.String(),
	})
	var dup *jobs.DuplicateError
	if errors.As(err, &dup) {
		return sqlc.FirewallApply{}, jobs.Record{}, ErrApplyInProgress
	}
	if err != nil {
		return sqlc.FirewallApply{}, jobs.Record{}, err
	}
	return rec, job, nil
}

func isActiveConflict(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505" && pe.ConstraintName == "firewall_applies_active_idx"
}

// Reporter receives job progress (*jobs.Job).
type Reporter interface {
	Progress(msg string, percent int)
	Logf(format string, args ...any)
}

// ApplyOutcome is the job result.
type ApplyOutcome struct {
	ApplyID uuid.UUID  `json:"apply_id"`
	State   ApplyState `json:"state"`
	Message string     `json:"message,omitempty"`
}

// runApply is the apply job: apply with rollback timer, force a reconnect,
// confirm over the new connection, otherwise detect the agent's rollback.
func (m *Manager) runApply(ctx context.Context, p applyPayload, r Reporter) (any, error) {
	rec, err := m.d.Store.GetFirewallApply(ctx, p.ApplyID)
	if err != nil {
		return nil, fmt.Errorf("load apply: %w", err)
	}
	if ApplyState(rec.State) != StatePlanned {
		r.Logf("apply is already %s", rec.State)
		return ApplyOutcome{ApplyID: rec.ID, State: ApplyState(rec.State)}, nil
	}
	rs, err := ParseRuleset(rec.Ruleset)
	if err != nil {
		return m.fail(ctx, rec.ID, []ApplyState{StatePlanned}, "stored ruleset is invalid: "+err.Error())
	}
	server := rec.ServerID
	if !m.d.Agent.IsConnected(server) {
		return m.fail(ctx, rec.ID, []ApplyState{StatePlanned}, "agent not connected")
	}

	// Snapshot of the current managed ruleset (for RollbackFirewall of a
	// confirmed apply); the agent keeps its own snapshot for the rollback.
	r.Progress("reading current firewall state", 5)
	st, err := m.get(ctx, server)
	switch {
	case err != nil:
		r.Logf("could not read the current state: %v", err)
	case st.PendingApplyID != "" && st.PendingApplyID != rec.ID.String():
		return m.fail(ctx, rec.ID, []ApplyState{StatePlanned}, "another firewall change is waiting for confirmation on the agent")
	case rec.PreviousRuleset == nil && st.Managed != nil:
		if err := m.d.Store.SetFirewallApplyPrevious(ctx, sqlc.SetFirewallApplyPreviousParams{PreviousRuleset: st.Managed.JSON(), ID: rec.ID}); err != nil {
			r.Logf("store previous ruleset: %v", err)
		}
	}

	var events <-chan updates.ConnectionEvent
	if m.d.Conns != nil {
		ch, unsub := m.d.Conns.Subscribe()
		defer unsub()
		events = ch
	}

	rollbackAfter := time.Duration(rec.RollbackAfterSeconds) * m.unit
	start := m.now()
	r.Progress(fmt.Sprintf("applying %d rules (automatic rollback after %ds without confirmation)", len(rs.Rules), rec.RollbackAfterSeconds), 20)
	actx, cancel := context.WithTimeout(ctx, m.cfg.ApplyTimeout.Duration)
	res, aerr := m.d.Agent.Apply(actx, server, ApplyRequest{
		ApplyID: rec.ID.String(), Ruleset: rs, RollbackAfter: time.Duration(rec.RollbackAfterSeconds) * time.Second,
		Force: p.Force, RequestedBy: rec.CreatedBy, AuditID: rec.ID.String(),
	})
	cancel()
	if errors.Is(aerr, ErrRejected) {
		return m.fail(ctx, rec.ID, []ApplyState{StatePlanned}, aerr.Error())
	}
	if aerr != nil {
		// Outcome unknown: the agent may have applied the ruleset. Treat it
		// as applied; without confirmation the agent rolls back by itself.
		r.Logf("apply outcome unknown (%v); continuing with the confirmation", aerr)
	} else if res.Backend != "" {
		r.Logf("applied with backend %s", res.Backend)
	}
	deadline := start.Add(rollbackAfter)
	n, err := m.d.Store.MarkFirewallApplyApplied(ctx, sqlc.MarkFirewallApplyAppliedParams{RollbackDeadline: &deadline, ID: rec.ID})
	if err != nil || n == 0 {
		// Canceled meanwhile (RollbackFirewall) or database trouble: do not
		// leave the ruleset active.
		m.bestEffortRollback(ctx, server, rec.ID, "apply canceled")
		if err != nil {
			return nil, fmt.Errorf("mark applied: %w", err)
		}
		return ApplyOutcome{ApplyID: rec.ID, State: StateRolledBack, Message: "canceled before the confirmation"}, nil
	}

	r.Progress("ruleset active, verifying that the agent can reconnect to the panel", 40)
	confirmBy := deadline.Add(-m.cfg.ConfirmMargin.Duration)
	since := m.now()
	m.d.Agent.Disconnect(server, "firewall apply: reconnect check")
	result, cerr := m.confirmLoop(ctx, server, rec.ID, rs, events, since, confirmBy)
	switch {
	case result == confirmOK:
		n, err := m.d.Store.FinishFirewallApply(context.WithoutCancel(ctx), sqlc.FinishFirewallApplyParams{
			State: string(StateConfirmed), ID: rec.ID, FromStates: []string{string(StateApplied)}})
		if err != nil {
			return nil, fmt.Errorf("mark confirmed: %w", err)
		}
		if n == 0 {
			cur, err := m.d.Store.GetFirewallApply(context.WithoutCancel(ctx), rec.ID)
			if err != nil {
				return nil, fmt.Errorf("load concurrently finished apply: %w", err)
			}
			m.d.Log.Warn("firewall apply transitioned concurrently before confirmation was recorded",
				"apply_id", rec.ID, "server_id", server, "state", cur.State, "error", cur.Error)
			r.Logf("apply transitioned concurrently to %s before confirmation was recorded", cur.State)
			return ApplyOutcome{ApplyID: rec.ID, State: ApplyState(cur.State), Message: cur.Error}, nil
		}
		r.Progress("confirmed over a new connection", 100)
		return ApplyOutcome{ApplyID: rec.ID, State: StateConfirmed}, nil
	case result == confirmAborted:
		r.Logf("apply was finished elsewhere")
		cur, err := m.d.Store.GetFirewallApply(context.WithoutCancel(ctx), rec.ID)
		if err != nil {
			return nil, err
		}
		return ApplyOutcome{ApplyID: rec.ID, State: ApplyState(cur.State), Message: cur.Error}, nil
	case ctx.Err() != nil:
		m.bestEffortRollback(ctx, server, rec.ID, "job canceled")
		return nil, context.Cause(ctx)
	case result == confirmRejected:
		r.Logf("confirmation rejected: %v", cerr)
	default:
		r.Logf("no confirmation before the deadline")
	}
	return m.detectRollback(ctx, r, rec.ID, server, rs, deadline, cerr)
}

type confirmResult int

const (
	confirmTimeout confirmResult = iota
	confirmOK
	confirmRejected
	confirmAborted
)

// confirmLoop waits for the reconnect and sends the confirmation until
// confirmBy. The agent's Confirm is not idempotent: when an attempt whose
// outcome is unknown (connection lost, timeout) is followed by a rejection,
// the agent's state decides whether the first attempt confirmed the apply.
func (m *Manager) confirmLoop(ctx context.Context, server, applyID uuid.UUID, applied Ruleset, events <-chan updates.ConnectionEvent, since, confirmBy time.Time) (confirmResult, error) {
	needNew := true
	uncertain := false
	var lastErr error
	for {
		if needNew {
			if !m.waitReconnect(ctx, server, events, since, confirmBy) {
				if lastErr == nil {
					lastErr = errors.New("the agent did not reconnect in time")
				}
				return confirmTimeout, lastErr
			}
			needNew = false
		}
		cur, err := m.d.Store.GetFirewallApply(ctx, applyID)
		if err == nil && ApplyState(cur.State) != StateApplied {
			return confirmAborted, nil
		}
		if !m.now().Before(confirmBy) {
			return confirmTimeout, lastErr
		}
		cctx, cancel := context.WithDeadline(ctx, confirmBy)
		_, err = m.d.Agent.Confirm(cctx, server, applyID.String(), "system")
		cancel()
		switch {
		case err == nil:
			return confirmOK, nil
		case errors.Is(err, ErrRejected):
			if uncertain && m.confirmedEarlier(ctx, server, applyID, applied) {
				return confirmOK, nil
			}
			return confirmRejected, err
		case errors.Is(err, ErrNotConnected):
			lastErr, needNew, since, uncertain = err, true, m.now(), true
		default:
			lastErr, uncertain = err, true
			if ctx.Err() != nil {
				return confirmTimeout, err
			}
			if !m.sleep(ctx, min(m.cfg.ConfirmRetryInterval.Duration, time.Until(confirmBy))) {
				return confirmTimeout, err
			}
		}
	}
}

// confirmedEarlier reports whether an earlier Confirm whose result was lost
// took effect: the agent has no pending apply any more and the applied
// ruleset is still the managed one (an automatic rollback would have
// restored the previous ruleset).
func (m *Manager) confirmedEarlier(ctx context.Context, server, applyID uuid.UUID, applied Ruleset) bool {
	st, err := m.get(ctx, server)
	if err != nil || st.PendingApplyID == applyID.String() {
		return false
	}
	return st.PendingApplyID == "" && st.Managed != nil && st.Managed.Equal(applied)
}

// waitReconnect waits until the agent has a control stream established after
// since. With connection events a connect event after since counts; polling
// counts a connection seen after the agent was seen offline, or one that is
// still there after DisconnectWait (the old stream is closed synchronously by
// Disconnect; the agent itself only accepts the confirmation over a stream
// established after the apply).
func (m *Manager) waitReconnect(ctx context.Context, server uuid.UUID, events <-chan updates.ConnectionEvent, since, until time.Time) bool {
	wait := until.Sub(m.now())
	if wait <= 0 {
		return false
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	poll := time.NewTicker(m.cfg.ReconnectPollInterval.Duration)
	defer poll.Stop()
	sawDown := false
	for {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return false
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if ev.AgentID != server {
				continue
			}
			if !ev.Connected {
				sawDown = true
			} else if !ev.At.Before(since) {
				return true
			}
		case <-poll.C:
			if !m.d.Agent.IsConnected(server) {
				sawDown = true
				continue
			}
			if sawDown || m.now().Sub(since) >= m.cfg.DisconnectWait.Duration {
				return true
			}
		}
	}
}

// detectRollback runs after a missed or rejected confirmation: it waits until
// the agent's deadline passed and the agent is reachable, then reads the
// state to decide between rolled_back and failed.
func (m *Manager) detectRollback(ctx context.Context, r Reporter, applyID, server uuid.UUID, applied Ruleset, deadline time.Time, cause error) (any, error) {
	r.Progress("not confirmed: the agent restores the previous ruleset automatically; verifying", -1)
	reason := "not confirmed in time"
	if cause != nil {
		reason = "not confirmed: " + cause.Error()
	}
	if !m.sleep(ctx, deadline.Add(m.cfg.ConfirmMargin.Duration).Sub(m.now())) {
		return m.unverified(ctx, applyID, reason)
	}
	until := m.now().Add(m.cfg.RollbackDetectTimeout.Duration)
	for m.now().Before(until) {
		if m.d.Agent.IsConnected(server) {
			st, err := m.get(ctx, server)
			if err == nil && st.PendingApplyID != applyID.String() {
				state, msg, err := m.classify(ctx, applyID, server, applied, st, reason, []ApplyState{StateApplied})
				if err != nil {
					return nil, err
				}
				r.Progress(msg, 100)
				return ApplyOutcome{ApplyID: applyID, State: state, Message: msg}, errors.New(msg)
			}
		}
		if !m.sleep(ctx, m.cfg.ReconnectPollInterval.Duration) {
			break
		}
	}
	return m.unverified(ctx, applyID, reason)
}

func (m *Manager) unverified(ctx context.Context, applyID uuid.UUID, reason string) (any, error) {
	msg := unverifiedPrefix + reason + "; the agent did not report back (it restores the previous ruleset automatically)"
	return m.fail(ctx, applyID, []ApplyState{StateApplied}, msg)
}

// classify decides from the observed state whether the agent rolled back.
func (m *Manager) classify(ctx context.Context, applyID, server uuid.UUID, applied Ruleset, st State, reason string, from []ApplyState) (ApplyState, string, error) {
	ctx = context.WithoutCancel(ctx)
	rec, err := m.d.Store.GetFirewallApply(ctx, applyID)
	if err != nil {
		return "", "", err
	}
	inFrom := false
	for _, s := range from {
		inFrom = inFrom || ApplyState(rec.State) == s
	}
	if !inFrom {
		// Finished meanwhile (e.g. by the agent's rollback event).
		return ApplyState(rec.State), "apply is " + rec.State + ": " + rec.Error, nil
	}
	var prev *Ruleset
	if rec.PreviousRuleset != nil {
		if p, err := ParseRuleset(rec.PreviousRuleset); err == nil {
			prev = &p
		}
	}
	appliedActive := st.Managed != nil && st.Managed.Equal(applied)
	if appliedActive && (prev == nil || !prev.Equal(applied)) {
		msg := reason + "; the new ruleset is still active although it was not confirmed"
		_, err := m.finish(ctx, applyID, StateFailed, msg, from)
		return StateFailed, msg, err
	}
	msg := "rolled back by the agent (" + reason + ")"
	if err := m.markRolledBack(ctx, server, applyID, msg, from, true); err != nil {
		return "", "", err
	}
	return StateRolledBack, msg, nil
}

// markRolledBack finishes an apply as rolled_back and, for automatic
// rollbacks, raises the "firewall_rolled_back" event once.
func (m *Manager) markRolledBack(ctx context.Context, server, applyID uuid.UUID, msg string, from []ApplyState, automatic bool) error {
	n, err := m.finish(ctx, applyID, StateRolledBack, msg, from)
	if err != nil {
		return err
	}
	if n == 1 && automatic && m.d.Events != nil {
		m.d.Events.Publish(server, &agentv1.Event{Kind: EventRolledBack, Message: truncate(msg, 400),
			Attributes: map[string]string{"apply_id": applyID.String()}})
	}
	return nil
}

func (m *Manager) finish(ctx context.Context, applyID uuid.UUID, state ApplyState, msg string, from []ApplyState) (int64, error) {
	fs := make([]string, len(from))
	for i, s := range from {
		fs[i] = string(s)
	}
	return m.d.Store.FinishFirewallApply(context.WithoutCancel(ctx), sqlc.FinishFirewallApplyParams{
		State: string(state), Error: truncate(msg, 2000), ID: applyID, FromStates: fs})
}

func (m *Manager) fail(ctx context.Context, applyID uuid.UUID, from []ApplyState, msg string) (any, error) {
	if _, err := m.finish(ctx, applyID, StateFailed, msg, from); err != nil {
		return nil, fmt.Errorf("%s (store: %w)", msg, err)
	}
	return ApplyOutcome{ApplyID: applyID, State: StateFailed, Message: msg}, errors.New(msg)
}

func (m *Manager) bestEffortRollback(ctx context.Context, server, applyID uuid.UUID, reason string) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.cfg.ObserveTimeout.Duration)
	defer cancel()
	if _, err := m.d.Agent.Rollback(rctx, server, applyID.String(), "system"); err != nil {
		m.d.Log.Warn("firewall rollback request failed (the agent rolls back by itself without confirmation)",
			"server_id", server, "apply_id", applyID, "err", err)
	}
	if _, err := m.finish(ctx, applyID, StateRolledBack, reason, []ApplyState{StateApplied, StatePlanned}); err != nil {
		m.d.Log.Warn("mark apply rolled back", "apply_id", applyID, "err", err)
	}
}

// sleep waits d (false if ctx ended first).
func (m *Manager) sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// RollbackPending rolls back an apply that waits for its confirmation (state
// applied) or cancels one that was not sent yet (planned).
func (m *Manager) RollbackPending(ctx context.Context, rec sqlc.FirewallApply, by string) (sqlc.FirewallApply, error) {
	switch ApplyState(rec.State) {
	case StatePlanned:
		if rec.JobID.Valid {
			if _, err := m.d.Jobs.Cancel(ctx, rec.JobID.UUID, by); err != nil && !errors.Is(err, jobs.ErrNotCancelable) && !errors.Is(err, jobs.ErrNotFound) {
				return rec, fmt.Errorf("cancel job: %w", err)
			}
		}
		n, err := m.finish(ctx, rec.ID, StateFailed, "canceled by "+by+" before it was applied", []ApplyState{StatePlanned})
		if err != nil {
			return rec, err
		}
		if n == 0 {
			cur, err := m.d.Store.GetFirewallApply(ctx, rec.ID)
			if err != nil {
				return rec, err
			}
			if ApplyState(cur.State) == StateApplied {
				return m.RollbackPending(ctx, cur, by)
			}
			return cur, nil
		}
	case StateApplied:
		actx, cancel := context.WithTimeout(ctx, m.cfg.ObserveTimeout.Duration)
		_, err := m.d.Agent.Rollback(actx, rec.ServerID, rec.ID.String(), by)
		cancel()
		if err != nil {
			return rec, err
		}
		if err := m.markRolledBack(ctx, rec.ServerID, rec.ID, "rolled back on request of "+by, []ApplyState{StateApplied}, false); err != nil {
			return rec, err
		}
	default:
		return rec, ErrNotRollbackable
	}
	return m.d.Store.GetFirewallApply(ctx, rec.ID)
}

// Observation is the current firewall state of a server.
type Observation struct {
	Connected  bool
	State      State
	Err        error
	Latest     *sqlc.FirewallApply
	Kubernetes bool
	Warnings   []Warning
}

// Observe reads the state from the agent and resolves applies whose rollback
// could not be verified before.
func (m *Manager) Observe(ctx context.Context, serverID uuid.UUID) (Observation, error) {
	o := Observation{Connected: m.d.Agent.IsConnected(serverID), Kubernetes: m.KubernetesNode(ctx, serverID)}
	if o.Connected {
		o.State, o.Err = m.get(ctx, serverID)
	} else {
		o.Err = ErrNotConnected
	}
	latest, err := m.d.Store.ListFirewallApplies(ctx, sqlc.ListFirewallAppliesParams{ServerID: serverID, MaxRows: 1})
	if err != nil {
		return o, err
	}
	if len(latest) == 1 {
		rec := latest[0]
		if (ApplyState(rec.State) == StatePlanned || ApplyState(rec.State) == StateApplied) &&
			(o.Err != nil || o.State.PendingApplyID != rec.ID.String()) {
			if recovered, next, rerr := m.recoverApplyIfOrphaned(ctx, m.d.Store, rec); rerr != nil {
				m.d.Log.Warn("recover orphaned firewall apply", "apply_id", rec.ID, "err", rerr)
			} else if recovered {
				rec = next
			}
		}
		if o.Err == nil && ApplyState(rec.State) == StateFailed && strings.HasPrefix(rec.Error, unverifiedPrefix) &&
			o.State.PendingApplyID != rec.ID.String() {
			if applied, err := ParseRuleset(rec.Ruleset); err == nil {
				reason := strings.TrimPrefix(rec.Error, unverifiedPrefix)
				if i := strings.Index(reason, ";"); i > 0 {
					reason = reason[:i]
				}
				if _, _, err := m.classify(ctx, rec.ID, serverID, applied, o.State, reason, []ApplyState{StateFailed}); err != nil {
					m.d.Log.Warn("resolve unverified firewall apply", "apply_id", rec.ID, "err", err)
				} else if cur, err := m.d.Store.GetFirewallApply(ctx, rec.ID); err == nil {
					rec = cur
				}
			}
		}
		o.Latest = &rec
	}
	if o.State.Managed != nil {
		o.Warnings = m.Analyze(*o.State.Managed, o.Kubernetes)
	}
	return o, nil
}

// HandleAgentEvent processes agent events (the gateway calls it for every
// Event; serverID is the authenticated agent). The agent's
// "firewall_rollback" event (attribute apply_id) marks the apply rolled_back
// and raises "firewall_rolled_back" once.
func (m *Manager) HandleAgentEvent(ctx context.Context, serverID uuid.UUID, ev *agentv1.Event) {
	if ev == nil || (ev.GetKind() != agentEventRollback && ev.GetKind() != EventRolledBack) {
		return
	}
	id, err := uuid.Parse(ev.GetAttributes()["apply_id"])
	if err != nil {
		return
	}
	rec, err := m.d.Store.GetFirewallApply(ctx, id)
	if err != nil || rec.ServerID != serverID {
		return // unknown apply or another server's: ignore (agent controlled input)
	}
	from := []ApplyState{StateApplied}
	if ApplyState(rec.State) == StateFailed && strings.HasPrefix(rec.Error, unverifiedPrefix) {
		from = []ApplyState{StateFailed}
	}
	msg := "rolled back by the agent"
	if s := sanitizeLine(ev.GetMessage()); s != "" {
		msg += ": " + truncate(s, 300)
	}
	if err := m.markRolledBack(ctx, serverID, id, msg, from, true); err != nil {
		m.d.Log.Warn("mark firewall apply rolled back", "apply_id", id, "err", err)
	}
}

// Connected reports whether the agent of a server is connected.
func (m *Manager) Connected(serverID uuid.UUID) bool { return m.d.Agent.IsConnected(serverID) }

// Optional capabilities implemented by *sqlc.Queries and *jobs.Engine so
// callers and fakes implementing only Store/JobQueue keep compiling.
type unfinishedLister interface {
	ListUnfinishedFirewallApplies(ctx context.Context) ([]sqlc.FirewallApply, error)
}

type jobGetter interface {
	Get(ctx context.Context, id uuid.UUID) (jobs.Record, error)
}

type applyFinisher interface {
	FinishFirewallApply(ctx context.Context, arg sqlc.FinishFirewallApplyParams) (int64, error)
}

// RecoverOrphanedApplies marks planned/applied firewall applies terminal when
// their job ended (succeeded, failed, canceled) or disappeared, so the active
// unique index never permanently wedges a server. Applied rows are prefixed
// with unverifiedPrefix so Observe/HandleAgentEvent can verify rollback later.
func (m *Manager) RecoverOrphanedApplies(ctx context.Context) (int64, error) {
	lister, ok := m.d.Store.(unfinishedLister)
	if !ok {
		return 0, nil
	}
	if _, ok := m.d.Jobs.(jobGetter); !ok {
		return 0, nil
	}
	rows, err := lister.ListUnfinishedFirewallApplies(ctx)
	if err != nil {
		return 0, err
	}
	var recovered int64
	var errs []error
	for _, rec := range rows {
		ok, _, rerr := m.recoverApplyIfOrphaned(ctx, m.d.Store, rec)
		if rerr != nil {
			errs = append(errs, fmt.Errorf("apply %s: %w", rec.ID, rerr))
			continue
		}
		if ok {
			recovered++
		}
	}
	return recovered, errors.Join(errs...)
}

func (m *Manager) recoverApplyIfOrphaned(ctx context.Context, fin applyFinisher, rec sqlc.FirewallApply) (bool, sqlc.FirewallApply, error) {
	state := ApplyState(rec.State)
	if state != StatePlanned && state != StateApplied {
		return false, rec, nil
	}
	jg, ok := m.d.Jobs.(jobGetter)
	if !ok {
		return false, rec, nil
	}
	var reason string
	if !rec.JobID.Valid {
		reason = "orphaned apply has no job"
	} else {
		job, err := jg.Get(ctx, rec.JobID.UUID)
		switch {
		case errors.Is(err, jobs.ErrNotFound):
			reason = "job no longer exists"
		case err != nil:
			return false, rec, err
		case !jobs.State(job.State).Final():
			return false, rec, nil
		case job.State == string(jobs.StateCanceled):
			if m.shouldDeferOrphanRecovery(state, rec, job) {
				return false, rec, nil
			}
			reason = "job canceled"
		default:
			if job.State == string(jobs.StateFailed) && isLeaseExpiryError(job.Error) && m.shouldDeferOrphanRecovery(state, rec, job) {
				return false, rec, nil
			}
			reason = "job " + job.State
			if job.Error != "" {
				reason += ": " + truncate(job.Error, 300)
			}
		}
	}
	var msg string
	if state == StateApplied {
		msg = unverifiedPrefix + reason + "; the agent restores the previous ruleset automatically"
	} else {
		msg = reason + " before the ruleset was applied"
	}
	msg = truncate(msg, 2000)
	n, err := fin.FinishFirewallApply(context.WithoutCancel(ctx), sqlc.FinishFirewallApplyParams{
		State: string(StateFailed), Error: msg, ID: rec.ID, FromStates: []string{string(state)},
	})
	if err != nil {
		return false, rec, err
	}
	if n == 0 {
		return false, rec, nil
	}
	rec.State = string(StateFailed)
	rec.Error = msg
	now := m.now()
	rec.FinishedAt = &now
	m.d.Log.Warn("recovered orphaned firewall apply", "apply_id", rec.ID, "server_id", rec.ServerID, "from_state", state, "reason", reason)
	return true, rec, nil
}

func isLeaseExpiryError(msg string) bool {
	return strings.Contains(strings.ToLower(msg), "lease expired")
}

// shouldDeferOrphanRecovery waits out the grace window after a canceled or
// lease-expired job so an in-flight apply or agent rollback can settle before
// the row is marked failed.
func (m *Manager) shouldDeferOrphanRecovery(state ApplyState, rec sqlc.FirewallApply, job jobs.Record) bool {
	var readyAt time.Time
	if job.FinishedAt != nil && !job.FinishedAt.IsZero() {
		readyAt = job.FinishedAt.Add(m.cfg.ApplyTimeout.Duration + m.cfg.ConfirmMargin.Duration)
	}
	if state == StateApplied && rec.RollbackDeadline != nil && !rec.RollbackDeadline.IsZero() {
		if rb := rec.RollbackDeadline.Add(m.cfg.ConfirmMargin.Duration); rb.After(readyAt) {
			readyAt = rb
		}
	}
	return !readyAt.IsZero() && m.now().Before(readyAt)
}
