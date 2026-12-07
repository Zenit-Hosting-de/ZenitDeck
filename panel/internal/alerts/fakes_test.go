package alerts

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fakeClock is a manually advanced clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fakeStore is an in-memory EvalStore.
type fakeStore struct {
	rules    []sqlc.AlertRule
	ruleCh   []sqlc.AlertRuleChannel
	servers  []sqlc.ListAlertServersRow
	labels   []sqlc.ServerLabel
	members  []sqlc.ListAlertClusterMembersRow
	metrics  map[uuid.UUID]sqlc.AlertLatestMetricsRow
	disks    []sqlc.AlertLatestDiskUsageRow
	silences []sqlc.AlertSilence
	alerts   map[uuid.UUID]*sqlc.Alert
	order    []uuid.UUID
	// failRules makes ListAlertRules fail (evaluation errors).
	failRules error
}

func newFakeStore() *fakeStore {
	return &fakeStore{metrics: map[uuid.UUID]sqlc.AlertLatestMetricsRow{}, alerts: map[uuid.UUID]*sqlc.Alert{}}
}

func (f *fakeStore) ListAlertRules(context.Context) ([]sqlc.AlertRule, error) {
	return f.rules, f.failRules
}
func (f *fakeStore) ListAlertRuleChannels(context.Context) ([]sqlc.AlertRuleChannel, error) {
	return f.ruleCh, nil
}
func (f *fakeStore) ListAlertServers(context.Context) ([]sqlc.ListAlertServersRow, error) {
	return f.servers, nil
}
func (f *fakeStore) ListServerLabels(context.Context) ([]sqlc.ServerLabel, error) {
	return f.labels, nil
}
func (f *fakeStore) ListAlertClusterMembers(context.Context) ([]sqlc.ListAlertClusterMembersRow, error) {
	return f.members, nil
}
func (f *fakeStore) AlertLatestMetrics(_ context.Context, since time.Time) ([]sqlc.AlertLatestMetricsRow, error) {
	var out []sqlc.AlertLatestMetricsRow
	for _, m := range f.metrics {
		if !m.Bucket.Before(since) {
			out = append(out, m)
		}
	}
	return out, nil
}
func (f *fakeStore) AlertLatestDiskUsage(_ context.Context, since time.Time) ([]sqlc.AlertLatestDiskUsageRow, error) {
	var out []sqlc.AlertLatestDiskUsageRow
	for _, d := range f.disks {
		if !d.Time.Before(since) {
			out = append(out, d)
		}
	}
	return out, nil
}
func (f *fakeStore) ListActiveAlertSilences(_ context.Context, now time.Time) ([]sqlc.AlertSilence, error) {
	var out []sqlc.AlertSilence
	for _, s := range f.silences {
		if !s.StartsAt.After(now) && s.EndsAt.After(now) {
			out = append(out, s)
		}
	}
	return out, nil
}
func (f *fakeStore) ListOpenAlerts(context.Context) ([]sqlc.Alert, error) {
	var out []sqlc.Alert
	for _, id := range f.order {
		if a, ok := f.alerts[id]; ok && (a.State == StatePending || a.State == StateFiring) {
			out = append(out, *a)
		}
	}
	return out, nil
}
func (f *fakeStore) InsertAlert(_ context.Context, p sqlc.InsertAlertParams) (sqlc.Alert, error) {
	for _, a := range f.alerts {
		if a.Fingerprint == p.Fingerprint && (a.State == StatePending || a.State == StateFiring) {
			return sqlc.Alert{}, &duplicateErr{}
		}
	}
	a := &sqlc.Alert{ID: p.ID, RuleID: p.RuleID, ServerID: p.ServerID, Fingerprint: p.Fingerprint, State: p.State,
		Severity: p.Severity, StartedAt: p.StartedAt, FiringAt: p.FiringAt, LastSeenAt: p.LastSeenAt,
		Suppressed: p.Suppressed, Value: p.Value, Details: p.Details}
	f.alerts[a.ID] = a
	f.order = append(f.order, a.ID)
	return *a, nil
}

type duplicateErr struct{}

func (*duplicateErr) Error() string { return "duplicate fingerprint" }

func (f *fakeStore) UpdateAlert(_ context.Context, p sqlc.UpdateAlertParams) (sqlc.Alert, error) {
	a, ok := f.alerts[p.ID]
	if !ok || (a.State != StatePending && a.State != StateFiring) {
		return sqlc.Alert{}, pgx.ErrNoRows
	}
	a.State, a.Severity, a.FiringAt, a.ResolvedAt = p.State, p.Severity, p.FiringAt, p.ResolvedAt
	a.LastNotifiedAt, a.NotifyCount, a.LastSeenAt = p.LastNotifiedAt, p.NotifyCount, p.LastSeenAt
	a.Suppressed, a.Value, a.Details = p.Suppressed, p.Value, p.Details
	return *a, nil
}
func (f *fakeStore) DeletePendingAlert(_ context.Context, id uuid.UUID) (int64, error) {
	if a, ok := f.alerts[id]; ok && a.State == StatePending {
		delete(f.alerts, id)
		return 1, nil
	}
	return 0, nil
}
func (f *fakeStore) DeleteResolvedAlertsBefore(_ context.Context, before *time.Time) (int64, error) {
	var n int64
	for id, a := range f.alerts {
		if a.State == StateResolved && a.ResolvedAt.Before(*before) {
			delete(f.alerts, id)
			n++
		}
	}
	return n, nil
}
func (f *fakeStore) DeleteAlertSilencesEndedBefore(context.Context, time.Time) (int64, error) {
	return 0, nil
}

// helpers to build data

func (f *fakeStore) addServer(t *testing.T, name, status string, lastSeen time.Time, cpus int32, labels map[string]string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	ls := lastSeen
	f.servers = append(f.servers, sqlc.ListAlertServersRow{ID: id, Name: name, Status: status, LastSeenAt: &ls,
		CreatedAt: lastSeen.Add(-time.Hour), CpuCount: cpus})
	for k, v := range labels {
		f.labels = append(f.labels, sqlc.ServerLabel{ServerID: id, Key: k, Value: v})
	}
	return id
}

func (f *fakeStore) setStatus(id uuid.UUID, status string, lastSeen time.Time) {
	for i := range f.servers {
		if f.servers[i].ID == id {
			f.servers[i].Status = status
			ls := lastSeen
			f.servers[i].LastSeenAt = &ls
		}
	}
}

func (f *fakeStore) addRule(t *testing.T, r Rule) uuid.UUID {
	t.Helper()
	if r.ID == uuid.Nil {
		r.ID = uuid.New()
	}
	if r.Severity == "" {
		r.Severity = SeverityWarning
	}
	scope, _ := json.Marshal(r.Scope)
	cond, _ := json.Marshal(r.Condition)
	f.rules = append(f.rules, sqlc.AlertRule{ID: r.ID, Name: r.Name, Scope: scope, ConditionKind: r.Condition.Kind(),
		Condition: cond, Severity: r.Severity, RepeatIntervalSeconds: int32(r.RepeatInterval / time.Second),
		Enabled: r.Enabled, SendResolved: r.SendResolved})
	for _, c := range r.ChannelIDs {
		f.ruleCh = append(f.ruleCh, sqlc.AlertRuleChannel{RuleID: r.ID, ChannelID: c})
	}
	return r.ID
}

func (f *fakeStore) setRuleEnabled(id uuid.UUID, enabled bool) {
	for i := range f.rules {
		if f.rules[i].ID == id {
			f.rules[i].Enabled = enabled
		}
	}
}

func (f *fakeStore) setCPU(server uuid.UUID, at time.Time, cpu float64) {
	m := f.metrics[server]
	m.ServerID, m.Bucket, m.Cpu = server, at, cpu
	if m.MemTotal == 0 {
		m.MemTotal, m.MemUsed = 1000, 100
	}
	f.metrics[server] = m
}

func (f *fakeStore) alertsList() []sqlc.Alert {
	var out []sqlc.Alert
	for _, id := range f.order {
		if a, ok := f.alerts[id]; ok {
			out = append(out, *a)
		}
	}
	return out
}

func (f *fakeStore) states() []string {
	var out []string
	for _, a := range f.alertsList() {
		out = append(out, a.State)
	}
	return out
}

// fakeDispatcher records notifications.
type fakeDispatcher struct {
	mu    sync.Mutex
	notes []Notification
}

func (d *fakeDispatcher) Dispatch(n Notification) {
	d.mu.Lock()
	d.notes = append(d.notes, n)
	d.mu.Unlock()
}

func (d *fakeDispatcher) kinds() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, n := range d.notes {
		out = append(out, n.Data.Status)
	}
	return out
}

func (d *fakeDispatcher) last() Notification {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.notes[len(d.notes)-1]
}

// fakeMaintenance is a static MaintenanceSource.
type fakeMaintenance map[uuid.UUID]time.Time

// fakeReboots is a PlannedRebootSource.
type fakeReboots map[uuid.UUID]time.Time

func (r fakeReboots) PlannedReboots() map[uuid.UUID]time.Time { return r }

func (m fakeMaintenance) MaintenanceUntil(context.Context) (map[uuid.UUID]time.Time, error) {
	return m, nil
}
