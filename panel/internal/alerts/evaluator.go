package alerts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// EvaluatorDeps are the dependencies of the evaluator.
type EvaluatorDeps struct {
	Store EvalStore
	// Maintenance reports maintenance windows; nil = none.
	Maintenance MaintenanceSource
	// Reboots reports planned reboots in progress (updates runner); they
	// suppress server_offline alerts only. nil = none.
	Reboots PlannedRebootSource
	// Events delivers agent events (unit_failed, ...); nil = none.
	Events EventSource
	// Notify queues notifications; nil = none are sent.
	Notify Dispatcher
	// Hub receives alert state changes for WatchAlerts; nil = none.
	Hub *Hub
	Log *slog.Logger
	// PublicURL of the panel (config public_url) for links in messages.
	PublicURL string
	// Now is the clock (tests); nil = time.Now.
	Now func() time.Time
	// Metrics records the evaluation metrics (zenitdeck_alert_evaluation*,
	// zenitdeck_alerts_open); nil = not exported.
	Metrics *telemetry.Metrics
}

// Evaluator evaluates the rules periodically and on agent events and drives
// the alert state machine:
//
//	(none) --breach--> pending --held for_seconds--> firing --clear--> resolved
//	pending --clear--> (deleted)
//
// State lives in the alerts table; the evaluator is its only writer except
// for acknowledgements (API). It must run in a single panel instance.
type Evaluator struct {
	d     EvaluatorDeps
	cfg   Config
	loc   *time.Location
	start time.Time

	snap        *snapshot
	lastCleanup time.Time
}

// NewEvaluator validates the configuration and returns an evaluator.
func NewEvaluator(cfg Config, d EvaluatorDeps) (*Evaluator, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if d.Store == nil || d.Log == nil {
		return nil, errors.New("alerts: evaluator needs a store and a logger")
	}
	if d.Maintenance == nil {
		d.Maintenance = NoMaintenance{}
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	d.Metrics = telemetry.Discard(d.Metrics)
	return &Evaluator{d: d, cfg: cfg, loc: cfg.location(), start: d.Now()}, nil
}

// Run evaluates every evaluation_interval and handles agent events until ctx
// is canceled.
func (e *Evaluator) Run(ctx context.Context) error {
	e.start = e.d.Now()
	t := time.NewTicker(e.cfg.EvaluationInterval.Duration)
	defer t.Stop()
	var events <-chan AgentEvent
	if e.d.Events != nil {
		events = e.d.Events.Events()
	}
	e.tickLogged(ctx)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			e.tickLogged(ctx)
		case ev := <-events:
			if err := e.HandleEvent(ctx, ev); err != nil && ctx.Err() == nil {
				e.d.Log.Error("alert event handling failed", "kind", ev.Kind, "server_id", ev.ServerID, "err", err)
			}
		}
	}
}

func (e *Evaluator) tickLogged(ctx context.Context) {
	if err := e.Tick(ctx); err != nil && ctx.Err() == nil {
		e.d.Log.Error("alert evaluation failed", "err", err)
	}
}

// ---------------------------------------------------------------- snapshot

type serverInfo struct {
	id       uuid.UUID
	name     string
	status   string
	lastSeen *time.Time
	created  time.Time
	cpuCount int32
	labels   map[string]string
	// clusters: logical cluster id -> roles of the server in it.
	clusters Memberships
}

type snapshot struct {
	rules       map[uuid.UUID]*Rule
	ruleOrder   []uuid.UUID
	servers     map[uuid.UUID]*serverInfo
	silences    []sqlc.AlertSilence
	maintenance map[uuid.UUID]time.Time
	reboots     map[uuid.UUID]time.Time // planned reboot in progress: end of the suppression
	open        map[string]*sqlc.Alert  // by fingerprint
}

func (e *Evaluator) load(ctx context.Context, now time.Time) (*snapshot, error) {
	st := e.d.Store
	ruleRows, err := st.ListAlertRules(ctx)
	if err != nil {
		return nil, err
	}
	rc, err := st.ListAlertRuleChannels(ctx)
	if err != nil {
		return nil, err
	}
	chans := map[uuid.UUID][]uuid.UUID{}
	for _, r := range rc {
		chans[r.RuleID] = append(chans[r.RuleID], r.ChannelID)
	}
	s := &snapshot{rules: map[uuid.UUID]*Rule{}, servers: map[uuid.UUID]*serverInfo{}, open: map[string]*sqlc.Alert{}}
	for _, row := range ruleRows {
		r, err := ruleFromRow(row, chans[row.ID])
		if err != nil {
			e.d.Log.Error("skipping invalid alert rule", "rule_id", row.ID, "err", err)
			continue
		}
		s.rules[r.ID] = &r
		s.ruleOrder = append(s.ruleOrder, r.ID)
	}
	srvs, err := st.ListAlertServers(ctx)
	if err != nil {
		return nil, err
	}
	for _, sv := range srvs {
		s.servers[sv.ID] = &serverInfo{id: sv.ID, name: sv.Name, status: sv.Status, lastSeen: sv.LastSeenAt,
			created: sv.CreatedAt, cpuCount: sv.CpuCount, labels: map[string]string{}}
	}
	labels, err := st.ListServerLabels(ctx)
	if err != nil {
		return nil, err
	}
	for _, l := range labels {
		if sv := s.servers[l.ServerID]; sv != nil {
			sv.labels[l.Key] = l.Value
		}
	}
	members, err := st.ListAlertClusterMembers(ctx)
	if err != nil {
		return nil, err
	}
	for _, m := range members {
		if sv := s.servers[m.ServerID]; sv != nil {
			if sv.clusters == nil {
				sv.clusters = Memberships{}
			}
			sv.clusters[m.ClusterID] = m.Roles
		}
	}
	if s.silences, err = st.ListActiveAlertSilences(ctx, now); err != nil {
		return nil, err
	}
	if s.maintenance, err = e.d.Maintenance.MaintenanceUntil(ctx); err != nil {
		// Maintenance is optional information; evaluate without it.
		e.d.Log.Warn("alert evaluation: maintenance windows unavailable", "err", err)
		s.maintenance = nil
	}
	if e.d.Reboots != nil {
		s.reboots = e.d.Reboots.PlannedReboots()
	}
	open, err := st.ListOpenAlerts(ctx)
	if err != nil {
		return nil, err
	}
	for i := range open {
		a := open[i]
		s.open[a.Fingerprint] = &a
	}
	return s, nil
}

func (s *snapshot) inScope(r *Rule, sv *serverInfo) bool {
	return r != nil && sv != nil && r.Scope.Matches(sv.id, sv.labels, sv.clusters)
}

// ---------------------------------------------------------------- tick

type metricData struct {
	latest map[uuid.UUID]sqlc.AlertLatestMetricsRow
	disks  map[uuid.UUID][]sqlc.AlertLatestDiskUsageRow
}

// observation is a breach of a rule on a server (instance).
type observation struct {
	fingerprint string
	value       float64
	since       time.Time // breach start if known, else zero (= now)
	details     map[string]string
}

// Tick runs one evaluation and records its metrics.
func (e *Evaluator) Tick(ctx context.Context) error {
	m := e.d.Metrics
	start := time.Now()
	err := e.tick(ctx)
	m.AlertEvaluationDuration.Observe(time.Since(start).Seconds())
	if err != nil {
		m.AlertEvaluations.WithLabelValues(telemetry.EvalError).Inc()
		return err
	}
	m.AlertEvaluations.WithLabelValues(telemetry.EvalOK).Inc()
	m.AlertLastEvalSuccess.Set(float64(e.d.Now().Unix()))
	open := map[string]int{StatePending: 0, StateFiring: 0}
	for _, a := range e.snap.open {
		if _, ok := open[a.State]; ok {
			open[a.State]++
		}
	}
	for state, n := range open {
		m.AlertsOpen.WithLabelValues(state).Set(float64(n))
	}
	return nil
}

func (e *Evaluator) tick(ctx context.Context) error {
	now := e.d.Now()
	snap, err := e.load(ctx, now)
	if err != nil {
		return err
	}
	var data metricData
	needMetrics := false
	for _, r := range snap.rules {
		if r.Enabled && r.Condition.Metric != nil {
			needMetrics = true
			break
		}
	}
	if needMetrics {
		if data, err = e.loadMetrics(ctx, now); err != nil {
			return err
		}
	}

	seen := map[string]bool{}
	known := map[[2]uuid.UUID]bool{}
	for _, rid := range snap.ruleOrder {
		r := snap.rules[rid]
		if !r.Enabled || r.Condition.isEvent() {
			continue
		}
		for _, sv := range snap.servers {
			if !snap.inScope(r, sv) {
				continue
			}
			obs, ok := e.observe(r, sv, data, now)
			if !ok {
				continue
			}
			known[[2]uuid.UUID{r.ID, sv.id}] = true
			for _, o := range obs {
				seen[o.fingerprint] = true
				e.breach(ctx, snap, r, sv, o, now)
			}
		}
	}

	for _, a := range sortedOpen(snap) {
		if seen[a.Fingerprint] {
			continue
		}
		r, sv := snap.rules[a.RuleID], snap.servers[a.ServerID]
		switch {
		case r == nil || !r.Enabled || !snap.inScope(r, sv):
			// Rule deleted/disabled or server out of scope: close silently.
			e.clear(ctx, snap, a, r, sv, now, false)
		case r.Condition.isEvent():
			if now.Sub(a.LastSeenAt) >= r.Condition.autoResolve(e.cfg.EventAutoResolve.Duration) {
				e.clear(ctx, snap, a, r, sv, now, true)
			}
		case known[[2]uuid.UUID{r.ID, sv.id}]:
			e.clear(ctx, snap, a, r, sv, now, true)
		case a.State == StatePending:
			// No data: a pending alert cannot prove its duration.
			e.clear(ctx, snap, a, r, sv, now, false)
		default:
			// No data for a firing alert: keep it (server_offline covers outages).
		}
	}

	for _, a := range sortedOpen(snap) {
		e.finish(ctx, snap, a, now)
	}
	e.snap = snap

	if now.Sub(e.lastCleanup) >= e.cfg.CleanupInterval.Duration {
		e.lastCleanup = now
		e.cleanup(ctx, now)
	}
	return nil
}

func sortedOpen(s *snapshot) []*sqlc.Alert {
	out := slices.Collect(maps.Values(s.open))
	slices.SortFunc(out, func(a, b *sqlc.Alert) int {
		if c := a.StartedAt.Compare(b.StartedAt); c != 0 {
			return c
		}
		return slices.Compare(a.ID[:], b.ID[:])
	})
	return out
}

func (e *Evaluator) loadMetrics(ctx context.Context, now time.Time) (metricData, error) {
	since := now.Add(-e.cfg.MetricLookback.Duration)
	rows, err := e.d.Store.AlertLatestMetrics(ctx, since)
	if err != nil {
		return metricData{}, err
	}
	d := metricData{latest: make(map[uuid.UUID]sqlc.AlertLatestMetricsRow, len(rows)), disks: map[uuid.UUID][]sqlc.AlertLatestDiskUsageRow{}}
	for _, r := range rows {
		d.latest[r.ServerID] = r
	}
	disks, err := e.d.Store.AlertLatestDiskUsage(ctx, since)
	if err != nil {
		return metricData{}, err
	}
	for _, r := range disks {
		d.disks[r.ServerID] = append(d.disks[r.ServerID], r)
	}
	return d, nil
}

// observe evaluates a tick-driven rule on a server. ok is false when there is
// no data to decide (unknown); obs holds the breaching instances.
func (e *Evaluator) observe(r *Rule, sv *serverInfo, d metricData, now time.Time) (obs []observation, ok bool) {
	c := r.Condition
	switch {
	case c.Offline != nil:
		if now.Sub(e.start) < e.cfg.StartupGrace.Duration {
			return nil, false
		}
		if sv.status != "offline" {
			return nil, true
		}
		since := sv.created
		if sv.lastSeen != nil {
			since = *sv.lastSeen
		}
		if since.Before(e.start) {
			since = e.start
		}
		return []observation{{fingerprint: fingerprint(r.ID, sv.id, ""), since: since, details: map[string]string{}}}, true
	case c.Metric != nil:
		m := c.Metric
		if m.Metric == MetricDiskUsedPercent {
			disks := d.disks[sv.id]
			if len(disks) == 0 {
				return nil, false
			}
			found := false
			for _, dk := range disks {
				if m.Mountpoint != "" && dk.Mountpoint != m.Mountpoint {
					continue
				}
				found = true
				if m.Compare(dk.UsedPercent) {
					key := ""
					if m.Mountpoint == "" {
						key = "mount=" + dk.Mountpoint
					}
					obs = append(obs, observation{fingerprint: fingerprint(r.ID, sv.id, key), value: dk.UsedPercent,
						details: map[string]string{"mountpoint": dk.Mountpoint}})
				}
			}
			return obs, found
		}
		row, have := d.latest[sv.id]
		if !have {
			return nil, false
		}
		var v float64
		switch m.Metric {
		case MetricCPU:
			v = row.Cpu
		case MetricMemUsedPercent:
			if row.MemTotal <= 0 {
				return nil, false
			}
			v = row.MemUsed * 100 / row.MemTotal
		case MetricSwapUsedPercent:
			if row.SwapTotal > 0 {
				v = row.SwapUsed * 100 / row.SwapTotal
			}
		case MetricLoad1PerCPU:
			if sv.cpuCount <= 0 {
				return nil, false
			}
			v = row.Load1 / float64(sv.cpuCount)
		case MetricNetRx:
			v = row.NetRx
		case MetricNetTx:
			v = row.NetTx
		default:
			return nil, false
		}
		if m.Compare(v) {
			return []observation{{fingerprint: fingerprint(r.ID, sv.id, ""), value: v, details: map[string]string{}}}, true
		}
		return nil, true
	}
	return nil, false
}

// fingerprint identifies an alert instance.
func fingerprint(ruleID, serverID uuid.UUID, key string) string {
	h := sha256.New()
	h.Write(ruleID[:])
	h.Write(serverID[:])
	h.Write([]byte(key))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// breach applies an observation that holds the condition: open a new alert
// or advance / refresh the open one.
func (e *Evaluator) breach(ctx context.Context, snap *snapshot, r *Rule, sv *serverInfo, o observation, now time.Time) {
	forDur := r.Condition.ForDuration()
	a := snap.open[o.fingerprint]
	if a == nil {
		started := now
		if !o.since.IsZero() && o.since.Before(now) {
			started = o.since
		}
		state := StatePending
		var firingAt *time.Time
		if now.Sub(started) >= forDur {
			state, firingAt = StateFiring, &now
		}
		details, _ := json.Marshal(o.details)
		value := o.value
		if r.Condition.isEvent() {
			value = 1
		}
		na, err := e.d.Store.InsertAlert(ctx, sqlc.InsertAlertParams{
			ID: newID(), RuleID: r.ID, ServerID: sv.id, Fingerprint: o.fingerprint, State: state, Severity: r.Severity,
			StartedAt: started, FiringAt: firingAt, LastSeenAt: now, Suppressed: e.suppressed(snap, r.ID, sv.id, now),
			Value: value, Details: details,
		})
		if err != nil {
			e.d.Log.Error("insert alert", "rule_id", r.ID, "server_id", sv.id, "err", err)
			return
		}
		snap.open[o.fingerprint] = &na
		e.publish(snap, &na, eventTypeFor(state), now)
		return
	}
	a.LastSeenAt = now
	if r.Condition.isEvent() {
		a.Value++
	} else {
		a.Value = o.value
	}
	if len(o.details) > 0 {
		a.Details, _ = json.Marshal(o.details)
	}
	a.Severity = r.Severity
	if a.State == StatePending && now.Sub(a.StartedAt) >= forDur {
		a.State, a.FiringAt = StateFiring, &now
		e.write(ctx, snap, a)
		e.publish(snap, a, apiv1.AlertEventType_ALERT_EVENT_TYPE_FIRING, now)
	}
	// Remaining field updates are written by finish.
}

// clear ends an open alert: pending alerts are deleted, firing ones resolved
// (with a resolved notification if notify and the rule asks for it).
func (e *Evaluator) clear(ctx context.Context, snap *snapshot, a *sqlc.Alert, r *Rule, sv *serverInfo, now time.Time, notify bool) {
	delete(snap.open, a.Fingerprint)
	if a.State == StatePending {
		if _, err := e.d.Store.DeletePendingAlert(ctx, a.ID); err != nil {
			e.d.Log.Error("delete pending alert", "alert_id", a.ID, "err", err)
			return
		}
		e.publish(snap, a, apiv1.AlertEventType_ALERT_EVENT_TYPE_CLEARED, now)
		return
	}
	suppressed := r != nil && sv != nil && e.suppressed(snap, r.ID, sv.id, now)
	a.State, a.ResolvedAt, a.Suppressed = StateResolved, &now, suppressed
	sendResolved := notify && r != nil && sv != nil && r.SendResolved && a.LastNotifiedAt != nil && !suppressed && len(r.ChannelIDs) > 0
	if sendResolved {
		a.LastNotifiedAt = &now
		a.NotifyCount++
	}
	if !e.write(ctx, snap, a) {
		return
	}
	e.publish(snap, a, apiv1.AlertEventType_ALERT_EVENT_TYPE_RESOLVED, now)
	if sendResolved {
		e.notify(r, sv, a, MsgResolved, now)
	}
}

// finish updates suppression, sends first and repeat notifications and
// persists the evaluator owned fields of an open alert.
func (e *Evaluator) finish(ctx context.Context, snap *snapshot, a *sqlc.Alert, now time.Time) {
	r, sv := snap.rules[a.RuleID], snap.servers[a.ServerID]
	if r == nil || sv == nil {
		return
	}
	a.Suppressed = e.suppressed(snap, r.ID, sv.id, now)
	kind := ""
	if a.State == StateFiring && !a.Suppressed && len(r.ChannelIDs) > 0 {
		switch {
		case a.LastNotifiedAt == nil:
			kind = MsgFiring
		case r.RepeatInterval > 0 && a.AcknowledgedAt == nil && now.Sub(*a.LastNotifiedAt) >= r.RepeatInterval:
			kind = MsgRepeat
		}
	}
	if kind != "" {
		a.LastNotifiedAt = &now
		a.NotifyCount++
	}
	if !e.write(ctx, snap, a) {
		return
	}
	if kind != "" {
		e.notify(r, sv, a, kind, now)
	}
}

// write persists a; on failure (e.g. the rule was deleted concurrently) the
// alert is dropped from the snapshot.
func (e *Evaluator) write(ctx context.Context, snap *snapshot, a *sqlc.Alert) bool {
	upd, err := e.d.Store.UpdateAlert(ctx, sqlc.UpdateAlertParams{
		ID: a.ID, State: a.State, Severity: a.Severity, FiringAt: a.FiringAt, ResolvedAt: a.ResolvedAt,
		LastNotifiedAt: a.LastNotifiedAt, NotifyCount: a.NotifyCount, LastSeenAt: a.LastSeenAt,
		Suppressed: a.Suppressed, Value: a.Value, Details: nonEmptyJSON(a.Details),
	})
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			e.d.Log.Error("update alert", "alert_id", a.ID, "err", err)
		}
		delete(snap.open, a.Fingerprint)
		return false
	}
	// Keep acknowledgement fields current (written by the API).
	a.AcknowledgedAt, a.AcknowledgedBy, a.AcknowledgeComment = upd.AcknowledgedAt, upd.AcknowledgedBy, upd.AcknowledgeComment
	return true
}

func nonEmptyJSON(b []byte) []byte {
	if len(b) == 0 {
		return []byte("{}")
	}
	return b
}

// suppressed reports whether a silence or the server's maintenance window
// covers the rule/server at now. A planned reboot in progress (issued by the
// updates runner, until the agent is back or the reconnect deadline passed)
// covers server_offline rules only.
func (e *Evaluator) suppressed(snap *snapshot, ruleID, serverID uuid.UUID, now time.Time) bool {
	if until, ok := snap.maintenance[serverID]; ok && until.After(now) {
		return true
	}
	if until, ok := snap.reboots[serverID]; ok && until.After(now) {
		if r := snap.rules[ruleID]; r != nil && r.Condition.Offline != nil {
			return true
		}
	}
	for _, s := range snap.silences {
		if !s.RuleID.Valid && !s.ServerID.Valid {
			continue
		}
		if s.RuleID.Valid && s.RuleID.UUID != ruleID {
			continue
		}
		if s.ServerID.Valid && s.ServerID.UUID != serverID {
			continue
		}
		if !s.StartsAt.After(now) && s.EndsAt.After(now) {
			return true
		}
	}
	return false
}

func (e *Evaluator) cleanup(ctx context.Context, now time.Time) {
	before := now.Add(-e.cfg.ResolvedRetention.Duration)
	if n, err := e.d.Store.DeleteResolvedAlertsBefore(ctx, &before); err != nil {
		e.d.Log.Error("delete old alerts", "err", err)
	} else if n > 0 {
		e.d.Log.Info("deleted resolved alerts", "count", n)
	}
	if _, err := e.d.Store.DeleteAlertSilencesEndedBefore(ctx, before); err != nil {
		e.d.Log.Error("delete old silences", "err", err)
	}
}

// ---------------------------------------------------------------- events

// HandleEvent evaluates an agent event against the event rules.
func (e *Evaluator) HandleEvent(ctx context.Context, ev AgentEvent) error {
	now := e.d.Now()
	if e.snap == nil {
		snap, err := e.load(ctx, now)
		if err != nil {
			return err
		}
		e.snap = snap
	}
	snap := e.snap
	sv := snap.servers[ev.ServerID]
	if sv == nil {
		// Unknown (e.g. just enrolled) server; picked up after the next tick.
		return nil
	}
	unit := ev.Attributes[EventAttrUnit]
	if (ev.Kind == EventUnitFailed || ev.Kind == EventUnitRecovered) && !validUnitName(unit) {
		e.d.Log.Warn("agent event with invalid unit name ignored", "server_id", ev.ServerID, "kind", ev.Kind)
		unit = ""
	}
	touched := map[string]bool{}
	if ev.Kind == EventUnitRecovered && unit != "" {
		for _, a := range sortedOpen(snap) {
			r := snap.rules[a.RuleID]
			if a.ServerID != sv.id || r == nil || r.Condition.UnitFailed == nil || detail(a, "unit") != unit {
				continue
			}
			e.clear(ctx, snap, a, r, sv, now, true)
		}
	}
	if ev.Kind == EventRebootNotRequired {
		for _, a := range sortedOpen(snap) {
			r := snap.rules[a.RuleID]
			if a.ServerID != sv.id || r == nil || r.Condition.AgentEvent == nil || r.Condition.AgentEvent.Kind != EventRebootRequired {
				continue
			}
			e.clear(ctx, snap, a, r, sv, now, true)
		}
	}
	for _, rid := range snap.ruleOrder {
		r := snap.rules[rid]
		if !r.Enabled || !snap.inScope(r, sv) {
			continue
		}
		var o observation
		switch c := r.Condition; {
		case c.UnitFailed != nil && ev.Kind == EventUnitFailed && unit != "" && c.UnitFailed.MatchUnit(unit):
			details := eventDetails(ev)
			details["unit"] = unit
			o = observation{fingerprint: fingerprint(r.ID, sv.id, "unit="+unit), details: details}
		case c.AgentEvent != nil && ev.Kind == c.AgentEvent.Kind:
			details := eventDetails(ev)
			fpKey := ""
			if ev.Kind != EventRebootRequired {
				fpKey = eventFingerprintKey(details)
			}
			o = observation{fingerprint: fingerprint(r.ID, sv.id, fpKey), details: details}
		default:
			continue
		}
		e.breach(ctx, snap, r, sv, o, now)
		touched[o.fingerprint] = true
	}
	for fp := range touched {
		if a := snap.open[fp]; a != nil {
			e.finish(ctx, snap, a, now)
		}
	}
	return nil
}

// volatileEventAttrs change between repeated occurrences of the same alert
// (for example consecutive backup failures or container restart cycles), so
// they are kept in alert details but excluded from the alert fingerprint.
var volatileEventAttrs = map[string]bool{
	"message":        true,
	"run_id":         true,
	"snapshot_id":    true,
	"trigger":        true,
	"restarts":       true,
	"window_seconds": true,
	"exit_code":      true,
	"truncated":      true,
	"server_name":    true,
}

func eventDetails(ev AgentEvent) map[string]string {
	d := make(map[string]string, len(ev.Attributes)+1)
	for k, v := range ev.Attributes {
		ck := sanitize(k, false)
		if ck == "" {
			continue
		}
		d[ck] = sanitize(v, false)
	}
	d["message"] = sanitize(ev.Message, false)
	return d
}

// eventFingerprintKey builds a deterministic, unambiguous key from sorted
// discriminating attributes so distinct events do not collide on one alert.
func eventFingerprintKey(attrs map[string]string) string {
	skipJobName := attrs["job_id"] != ""
	skipContainerName := attrs["container_id"] != ""
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		if volatileEventAttrs[k] {
			continue
		}
		if skipJobName && k == "job_name" {
			continue
		}
		if skipContainerName && k == "container_name" {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return ""
	}
	slices.Sort(keys)
	var b strings.Builder
	for _, k := range keys {
		v := attrs[k]
		b.WriteString(strconv.Itoa(len(k)))
		b.WriteByte(':')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(strconv.Itoa(len(v)))
		b.WriteByte(':')
		b.WriteString(v)
		b.WriteByte(';')
	}
	return b.String()
}

func detail(a *sqlc.Alert, key string) string {
	var m map[string]string
	if json.Unmarshal(a.Details, &m) != nil {
		return ""
	}
	return m[key]
}

// ---------------------------------------------------------------- output

func eventTypeFor(state string) apiv1.AlertEventType {
	if state == StateFiring {
		return apiv1.AlertEventType_ALERT_EVENT_TYPE_FIRING
	}
	return apiv1.AlertEventType_ALERT_EVENT_TYPE_PENDING
}

func (e *Evaluator) publish(snap *snapshot, a *sqlc.Alert, t apiv1.AlertEventType, now time.Time) {
	if e.d.Hub == nil {
		return
	}
	ruleName, serverName := "", ""
	if r := snap.rules[a.RuleID]; r != nil {
		ruleName = r.Name
	}
	if sv := snap.servers[a.ServerID]; sv != nil {
		serverName = sv.name
	}
	e.d.Hub.Publish(&apiv1.AlertEvent{Type: t, Alert: AlertProto(*a, ruleName, serverName), Time: timestamppb.New(now)})
}

func (e *Evaluator) notify(r *Rule, sv *serverInfo, a *sqlc.Alert, kind string, now time.Time) {
	if e.d.Notify == nil || len(r.ChannelIDs) == 0 {
		return
	}
	e.d.Notify.Dispatch(Notification{AlertID: a.ID, ChannelIDs: slices.Clone(r.ChannelIDs), Data: e.templateData(r, sv, a, kind, now)})
}

func (e *Evaluator) templateData(r *Rule, sv *serverInfo, a *sqlc.Alert, kind string, now time.Time) TemplateData {
	details := map[string]string{}
	_ = json.Unmarshal(a.Details, &details)
	d := TemplateData{
		Status: kind, StatusText: statusText[kind], Rule: r.Name, Description: r.Description,
		Severity: r.Severity, SeverityText: severityText[r.Severity], Server: sv.name, ServerID: sv.id.String(),
		Condition: describeCondition(r.Condition), Mountpoint: details["mountpoint"], Unit: details["unit"],
		Details: details, StartedAt: formatTime(a.StartedAt, e.loc), Link: ServerLink(e.d.PublicURL, sv.id),
	}
	if m := r.Condition.Metric; m != nil {
		d.Metric = metricText[m.Metric]
		d.Value = formatMetricValue(m.Metric, a.Value)
		d.Threshold = formatMetricValue(m.Metric, m.Threshold)
	}
	if a.ResolvedAt != nil {
		d.ResolvedAt = formatTime(*a.ResolvedAt, e.loc)
		d.Duration = formatDuration(a.ResolvedAt.Sub(a.StartedAt))
	} else {
		d.Duration = formatDuration(now.Sub(a.StartedAt))
	}
	return d
}

// ServerLink returns the panel URL of a server ("" without public URL).
func ServerLink(publicURL string, id uuid.UUID) string {
	if publicURL == "" {
		return ""
	}
	return publicURL + "/servers/" + id.String()
}

// AlertProto converts a stored alert for the API.
func AlertProto(a sqlc.Alert, ruleName, serverName string) *apiv1.Alert {
	pb := &apiv1.Alert{
		Id: a.ID.String(), RuleId: a.RuleID.String(), RuleName: ruleName, ServerId: a.ServerID.String(),
		ServerName: serverName, State: stateToProto(a.State), Severity: severityToProto[a.Severity],
		Fingerprint: a.Fingerprint, Value: a.Value, StartedAt: timestamppb.New(a.StartedAt),
		FiringAt: tsPtr(a.FiringAt), ResolvedAt: tsPtr(a.ResolvedAt), LastNotifiedAt: tsPtr(a.LastNotifiedAt),
		AcknowledgedBy: a.AcknowledgedBy, AcknowledgedAt: tsPtr(a.AcknowledgedAt), AcknowledgeComment: a.AcknowledgeComment,
		Suppressed: a.Suppressed, Details: map[string]string{},
	}
	_ = json.Unmarshal(a.Details, &pb.Details)
	return pb
}

func stateToProto(s string) apiv1.AlertState {
	switch s {
	case StatePending:
		return apiv1.AlertState_ALERT_STATE_PENDING
	case StateFiring:
		return apiv1.AlertState_ALERT_STATE_FIRING
	case StateResolved:
		return apiv1.AlertState_ALERT_STATE_RESOLVED
	}
	return apiv1.AlertState_ALERT_STATE_UNSPECIFIED
}

func tsPtr(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}

func newID() uuid.UUID {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.New()
	}
	return id
}
