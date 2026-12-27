package drift

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

const (
	maxDiffPathLen  = 256
	maxDiffValueLen = maxSysctlValue
	maxSummaryLen   = 1000
	maxMsgLen       = 1000
)

// KindCheck is the job kind of a drift check.
const KindCheck = "drift.check"

// Store is the database access of the package (*sqlc.Queries).
type Store interface {
	GetLogicalCluster(ctx context.Context, id uuid.UUID) (sqlc.LogicalCluster, error)
	ListConfigItems(ctx context.Context, clusterID uuid.UUID) ([]sqlc.ClusterConfigItem, error)
	ListClusterMembers(ctx context.Context, clusterID uuid.UUID) ([]sqlc.ListClusterMembersRow, error)
	UpsertDriftReport(ctx context.Context, arg sqlc.UpsertDriftReportParams) error
	DeleteDriftReportsOfNonMembers(ctx context.Context, clusterID uuid.UUID) (int64, error)
}

var _ Store = (*sqlc.Queries)(nil)

// Item is a configuration item as used for observation and reconcile (a
// snapshot: a rollout keeps the version it was planned with).
type Item struct {
	ID      uuid.UUID       `json:"id"`
	Name    string          `json:"name"`
	Kind    string          `json:"kind"`
	Version int32           `json:"version"`
	Spec    json.RawMessage `json:"spec"`
	Roles   []string        `json:"roles,omitempty"`
}

// ItemFromRow converts a database row.
func ItemFromRow(r sqlc.ClusterConfigItem) Item {
	return Item{ID: r.ID, Name: r.Name, Kind: r.Kind, Version: r.Version, Spec: r.Spec, Roles: r.Roles}
}

// CheckPayload is the payload of drift.check.
type CheckPayload struct {
	ClusterID uuid.UUID   `json:"cluster_id"`
	ItemIDs   []uuid.UUID `json:"item_ids,omitempty"`
	ServerIDs []uuid.UUID `json:"server_ids,omitempty"`
	// SkipUnavailable skips members whose agent is not connected or that
	// are in maintenance (periodic checks); their reports stay as they are.
	SkipUnavailable bool `json:"skip_unavailable,omitempty"`
}

// CheckResult is the result of drift.check.
type CheckResult struct {
	Checked   int `json:"checked"`
	InSync    int `json:"in_sync"`
	OutOfSync int `json:"out_of_sync"`
	Errors    int `json:"errors"`
	// Skipped counts the servers left out by SkipUnavailable.
	Skipped int `json:"skipped,omitempty"`
}

// Output receives progress lines (*jobs.Job).
type Output interface {
	Progress(msg string, percent int)
	Log(msg string)
}

// Checker observes items on servers, stores drift reports and reconciles.
type Checker struct {
	store  Store
	agents Agent
	reg    *Registry
	cfg    Config
	log    *slog.Logger
	now    func() time.Time
	// metrics records zenitdeck_drift_checks_total.
	metrics *telemetry.Metrics
}

// NewChecker creates the checker.
func NewChecker(store Store, agents Agent, reg *Registry, cfg Config, log *slog.Logger) (*Checker, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if store == nil || agents == nil || reg == nil || log == nil {
		return nil, errors.New("drift: missing dependency")
	}
	return &Checker{store: store, agents: agents, reg: reg, cfg: cfg, log: log.With("component", "drift"), now: time.Now,
		metrics: telemetry.Discard(nil)}, nil
}

// SetMetrics sets the metrics that record zenitdeck_drift_checks_total
// (call before the checker is used).
func (c *Checker) SetMetrics(m *telemetry.Metrics) { c.metrics = telemetry.Discard(m) }

// Registry returns the kind registry.
func (c *Checker) Registry() *Registry { return c.reg }

// Config returns the configuration.
func (c *Checker) Config() Config { return c.cfg }

// Register registers the drift.check job handler. Checks are read-only and
// idempotent (requeued after a crash).
func (c *Checker) Register(e *jobs.Engine) error {
	return e.Register(KindCheck, func(ctx context.Context, j *jobs.Job) (any, error) {
		var p CheckPayload
		if err := j.Decode(&p); err != nil {
			return nil, err
		}
		return c.Check(ctx, p, j.CreatedBy, "job:"+j.ID.String(), j)
	}, jobs.KindOptions{MaxAttempts: 2, Timeout: c.cfg.CheckTimeout.Duration, OnLeaseExpiry: jobs.LeaseRequeue})
}

// ValidateSpec validates and normalizes a spec of kind (size and kind rules).
func (c *Checker) ValidateSpec(kind string, spec json.RawMessage) (json.RawMessage, error) {
	k, ok := c.reg.Get(kind)
	if !ok {
		return nil, fmt.Errorf("unknown config item kind %q", truncate(kind, 32))
	}
	if len(spec) > c.cfg.MaxSpecBytes {
		return nil, fmt.Errorf("spec larger than %d bytes", c.cfg.MaxSpecBytes)
	}
	return k.Validate(spec, c.cfg.Limits())
}

type pair struct {
	member sqlc.ListClusterMembersRow
	item   Item
}

// Check observes the selected items on the selected members and stores the
// reports.
func (c *Checker) Check(ctx context.Context, p CheckPayload, requestedBy, auditID string, out Output) (CheckResult, error) {
	var res CheckResult
	if _, err := c.store.GetLogicalCluster(ctx, p.ClusterID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return res, errors.New("cluster not found")
		}
		return res, jobs.Retryable(err)
	}
	rows, err := c.store.ListConfigItems(ctx, p.ClusterID)
	if err != nil {
		return res, jobs.Retryable(err)
	}
	members, err := c.store.ListClusterMembers(ctx, p.ClusterID)
	if err != nil {
		return res, jobs.Retryable(err)
	}
	if _, err := c.store.DeleteDriftReportsOfNonMembers(ctx, p.ClusterID); err != nil {
		c.log.Warn("delete stale drift reports", "cluster_id", p.ClusterID, "err", err)
	}
	var items []Item
	for _, r := range rows {
		if len(p.ItemIDs) == 0 || slices.Contains(p.ItemIDs, r.ID) {
			items = append(items, ItemFromRow(r))
		}
	}
	// Group the work per server: one server's items are observed sequentially
	// (the agent serializes package operations anyway).
	perServer := map[uuid.UUID][]pair{}
	var order []uuid.UUID
	now := c.now()
	for _, m := range members {
		if len(p.ServerIDs) > 0 && !slices.Contains(p.ServerIDs, m.ServerID) {
			continue
		}
		if p.SkipUnavailable && !c.available(m, now) {
			res.Skipped++
			continue
		}
		for _, it := range items {
			if !Applies(it.Roles, m.Roles) {
				continue
			}
			if _, seen := perServer[m.ServerID]; !seen {
				order = append(order, m.ServerID)
			}
			perServer[m.ServerID] = append(perServer[m.ServerID], pair{member: m, item: it})
		}
	}
	total := 0
	for _, ps := range perServer {
		total += len(ps)
	}
	if total == 0 {
		out.Progress("nothing to check", 100)
		return res, nil
	}
	out.Progress(fmt.Sprintf("checking %d items on %d servers", total, len(order)), 0)

	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		sem  = make(chan struct{}, c.cfg.Concurrency)
		done int
	)
loop:
	for _, sid := range order {
		if ctx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break loop
		}
		if ctx.Err() != nil {
			<-sem
			break
		}
		work := perServer[sid]
		wg.Go(func() {
			defer func() { <-sem }()
			for _, w := range work {
				if ctx.Err() != nil {
					return
				}
				_, diffs, oerr := c.observeAndStore(ctx, p.ClusterID, w.member.ServerID, w.item, requestedBy, auditID)
				mu.Lock()
				done++
				res.Checked++
				result := telemetry.DriftClean
				switch {
				case oerr != nil:
					result = telemetry.DriftError
					if ctx.Err() != nil {
						result = "" // interrupted (shutdown, cancel): not an observation
					}
					res.Errors++
					out.Log(fmt.Sprintf("%s / %s: %s", textutil.Clean(w.member.ServerName, 256), textutil.Clean(w.item.Name, 256), cleanMsg(oerr.Error(), maxMsgLen)))
				case len(diffs) == 0:
					res.InSync++
				default:
					result = telemetry.DriftDrift
					res.OutOfSync++
					out.Log(fmt.Sprintf("%s / %s: %d differences", textutil.Clean(w.member.ServerName, 256), textutil.Clean(w.item.Name, 256), len(diffs)))
				}
				if result != "" {
					c.metrics.DriftChecks.WithLabelValues(result).Inc()
				}
				n := done
				mu.Unlock()
				out.Progress(fmt.Sprintf("%d/%d checked", n, total), n*100/total)
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return res, err
	}
	out.Progress(fmt.Sprintf("%d in sync, %d drifted, %d errors", res.InSync, res.OutOfSync, res.Errors), 100)
	return res, nil
}

// available reports whether a member's agent is connected and the server is
// not in maintenance.
func (c *Checker) available(m sqlc.ListClusterMembersRow, now time.Time) bool {
	if m.MaintenanceUntil != nil && m.MaintenanceUntil.After(now) {
		return false
	}
	return c.agents.IsConnected(m.ServerID)
}

// Observe reads the state of item on a server and compares it.
func (c *Checker) Observe(ctx context.Context, serverID uuid.UUID, item Item, requestedBy, auditID string) (json.RawMessage, []Diff, error) {
	k, ok := c.reg.Get(item.Kind)
	if !ok {
		return nil, nil, fmt.Errorf("unsupported config item kind %q", truncate(item.Kind, 32))
	}
	act, decode, err := k.ObserveAction(item.Spec)
	if err != nil {
		return nil, nil, err
	}
	res, err := c.execute(ctx, serverID, act, requestedBy, auditID)
	if err != nil {
		return nil, nil, err
	}
	observed, err := decode(res)
	if err != nil {
		return nil, nil, err
	}
	observed = cleanJSON(observed)
	diffs, err := k.Compare(item.Spec, observed)
	if err != nil {
		return observed, nil, err
	}
	return observed, sanitizeDiffs(diffs), nil
}

func (c *Checker) observeAndStore(ctx context.Context, clusterID, serverID uuid.UUID, item Item, requestedBy, auditID string) (json.RawMessage, []Diff, error) {
	observed, diffs, err := c.Observe(ctx, serverID, item, requestedBy, auditID)
	if ctx.Err() != nil {
		return observed, diffs, ctx.Err() // do not store "canceled" as an observation
	}
	c.storeReport(ctx, clusterID, serverID, item, observed, diffs, err)
	return observed, diffs, err
}

func (c *Checker) storeReport(ctx context.Context, clusterID, serverID uuid.UUID, item Item, observed json.RawMessage, diffs []Diff, oerr error) {
	observed = cleanJSON(observed)
	diffs = sanitizeDiffs(diffs)
	if diffs == nil {
		diffs = []Diff{}
	}
	p := sqlc.UpsertDriftReportParams{
		ClusterID: clusterID, ServerID: serverID, ItemID: item.ID, ItemVersion: item.Version,
		InSync: oerr == nil && len(diffs) == 0, Observed: observed, Diff: mustJSON(diffs),
	}
	if oerr != nil {
		p.Error = cleanMsg(oerr.Error(), maxMsgLen)
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := c.store.UpsertDriftReport(sctx, p); err != nil {
		// The item or the membership may have been deleted meanwhile.
		c.log.Warn("store drift report", "cluster_id", clusterID, "server_id", serverID, "item_id", item.ID, "err", err)
	}
}

// ReconcileResult describes the reconcile of one item on one server.
type ReconcileResult struct {
	ItemID  uuid.UUID `json:"item_id"`
	Name    string    `json:"name"`
	Kind    string    `json:"kind"`
	Changed bool      `json:"changed"`
	Summary string    `json:"summary,omitempty"`
	Before  []Diff    `json:"before,omitempty"`
	After   []Diff    `json:"after,omitempty"`
	Error   string    `json:"error,omitempty"`
}

// ReconcileItem observes item on a server and, if it drifted, applies the
// kind's reconcile action and verifies the result. The drift report is
// updated with the final observation. A remaining drift is an error.
func (c *Checker) ReconcileItem(ctx context.Context, clusterID, serverID uuid.UUID, item Item, requestedBy, auditID string) (ReconcileResult, error) {
	res := ReconcileResult{ItemID: item.ID, Name: textutil.Clean(item.Name, 256), Kind: textutil.Clean(item.Kind, 32)}
	fail := func(err error) (ReconcileResult, error) {
		res.Error = cleanMsg(err.Error(), maxMsgLen)
		return res, err
	}
	k, ok := c.reg.Get(item.Kind)
	if !ok {
		return fail(fmt.Errorf("unsupported config item kind %q", truncate(item.Kind, 32)))
	}
	observed, diffs, err := c.Observe(ctx, serverID, item, requestedBy, auditID)
	if err != nil {
		if ctx.Err() == nil {
			c.storeReport(ctx, clusterID, serverID, item, observed, diffs, err)
		}
		return fail(err)
	}
	res.Before = sanitizeDiffs(diffs)
	if len(diffs) == 0 {
		c.storeReport(ctx, clusterID, serverID, item, observed, diffs, nil)
		return res, nil
	}
	act, err := k.ReconcileAction(item.Spec, observed, c.cfg.Limits())
	if err != nil {
		c.storeReport(ctx, clusterID, serverID, item, observed, diffs, nil)
		return fail(err)
	}
	res.Summary = cleanMsg(act.Summary, maxSummaryLen)
	r, err := c.execute(ctx, serverID, act, requestedBy, auditID)
	if err == nil && act.Check != nil {
		err = act.Check(r)
	}
	res.Changed = err == nil || r != nil
	if err != nil {
		if ctx.Err() == nil {
			c.storeReport(ctx, clusterID, serverID, item, observed, diffs, nil)
		}
		return fail(err)
	}
	observed, diffs, err = c.Observe(ctx, serverID, item, requestedBy, auditID)
	if ctx.Err() == nil {
		c.storeReport(ctx, clusterID, serverID, item, observed, diffs, err)
	}
	if err != nil {
		return fail(fmt.Errorf("verify: %w", err))
	}
	res.After = sanitizeDiffs(diffs)
	if len(diffs) > 0 {
		return fail(fmt.Errorf("still drifted after reconcile: %s", describe(diffs)))
	}
	return res, nil
}

// AgentError is an error reported by the agent in an ActionResult.
type AgentError struct{ Msg string }

func (e *AgentError) Error() string { return "agent: " + e.Msg }

func (c *Checker) execute(ctx context.Context, serverID uuid.UUID, act Action, requestedBy, auditID string) (*agentv1.ActionResult, error) {
	if !c.agents.IsConnected(serverID) {
		return nil, errors.New("agent not connected")
	}
	timeout := c.cfg.ObserveTimeout.Duration
	if act.Long {
		timeout = c.cfg.ApplyTimeout.Duration
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := c.agents.Execute(ctx, gateway.Request{AgentID: serverID, RequestedBy: requestedBy, AuditID: auditID, Set: act.Set})
	if err != nil {
		if errors.Is(err, gateway.ErrNotConnected) {
			return nil, errors.New("agent not connected")
		}
		return nil, err
	}
	switch res.GetStatus() {
	case agentv1.ResultStatus_RESULT_STATUS_OK:
		return res, nil
	case agentv1.ResultStatus_RESULT_STATUS_CANCELED:
		return res, &AgentError{Msg: "canceled"}
	}
	msg := cleanMsg(res.GetError(), maxMsgLen)
	if msg == "" {
		msg = "action failed"
	}
	return res, &AgentError{Msg: msg}
}

func describe(diffs []Diff) string {
	parts := make([]string, 0, min(len(diffs), 5))
	for i, d := range diffs {
		if i == 5 {
			parts = append(parts, fmt.Sprintf("and %d more", len(diffs)-5))
			break
		}
		parts = append(parts, fmt.Sprintf("%s: want %q, have %q",
			cleanMsg(d.Path, maxDiffPathLen), cleanMsg(d.Expected, 256), cleanMsg(d.Actual, 256)))
	}
	return strings.Join(parts, "; ")
}

// cleanMsg removes control characters, NUL bytes, and invalid UTF-8, and
// bounds the length to at most n bytes on a UTF-8 rune boundary (n <= 0 means
// no limit).
func cleanMsg(s string, n int) string {
	var b strings.Builder
	if n > 0 {
		b.Grow(min(len(s), n))
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == utf8.RuneError {
			continue
		}
		if n > 0 && b.Len()+utf8.RuneLen(r) > n {
			break
		}
		b.WriteRune(r)
	}
	return textutil.Clean(b.String(), n)
}

func sanitizeDiffs(diffs []Diff) []Diff {
	if len(diffs) == 0 {
		return diffs
	}
	var out []Diff
	for i, d := range diffs {
		p := textutil.Clean(d.Path, maxDiffPathLen)
		exp := textutil.Clean(d.Expected, maxDiffValueLen)
		act := textutil.Clean(d.Actual, maxDiffValueLen)
		if (p != d.Path || exp != d.Expected || act != d.Actual) && out == nil {
			out = make([]Diff, len(diffs))
			copy(out, diffs[:i])
		}
		if out != nil {
			out[i] = Diff{Path: p, Expected: exp, Actual: act}
		}
	}
	if out != nil {
		return out
	}
	return diffs
}

func cleanJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage(`{}`)
	}
	if utf8.Valid(raw) && bytes.IndexByte(raw, 0) < 0 && !bytes.Contains(raw, []byte(`\u0000`)) {
		return raw
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return json.RawMessage(`{}`)
	}
	return mustJSON(textutil.CleanValue(v, maxDiffValueLen))
}

func joinCleanBounded(items []string, sep string, limit int) string {
	var b strings.Builder
	for _, item := range items {
		cleaned := cleanMsg(item, limit)
		if cleaned == "" {
			continue
		}
		need := len(cleaned)
		if b.Len() > 0 {
			need += len(sep)
		}
		if b.Len()+need > limit {
			if b.Len() == 0 {
				return textutil.Clean(cleaned, limit)
			}
			break
		}
		if b.Len() > 0 {
			b.WriteString(sep)
		}
		b.WriteString(cleaned)
	}
	return b.String()
}
