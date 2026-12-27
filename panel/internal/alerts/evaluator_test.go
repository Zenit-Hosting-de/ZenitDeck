package alerts

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// env is the world of one evaluator test case.
type env struct {
	t       *testing.T
	f       *fakeStore
	clock   *fakeClock
	disp    *fakeDispatcher
	maint   fakeMaintenance
	reboots fakeReboots
	hub     *Hub
	sub     *Subscription
	ev      *Evaluator
	server  uuid.UUID
	other   uuid.UUID
	rule    uuid.UUID
	ch      uuid.UUID
	// clusterID is the logical cluster of cluster-scoped test rules.
	clusterID uuid.UUID
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, f: newFakeStore(), clock: newClock(), disp: &fakeDispatcher{}, maint: fakeMaintenance{}, reboots: fakeReboots{},
		hub: NewHub(100), ch: uuid.New()}
	e.server = e.f.addServer(t, "web-1", "online", e.clock.Now(), 4, map[string]string{"env": "prod"})
	e.other = e.f.addServer(t, "db-1", "online", e.clock.Now(), 2, map[string]string{"env": "dev"})
	e.sub = e.hub.Subscribe()
	cfg := DefaultConfig()
	cfg.StartupGrace.Duration = time.Minute
	cfg.EventAutoResolve.Duration = time.Hour
	ev, err := NewEvaluator(cfg, EvaluatorDeps{Store: e.f, Maintenance: e.maint, Reboots: e.reboots, Notify: e.disp, Hub: e.hub,
		Log: quietLog(), PublicURL: "https://deck.example.org", Now: e.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	e.ev = ev
	return e
}

func (e *env) tick() {
	e.t.Helper()
	if err := e.ev.Tick(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) event(server uuid.UUID, kind string, attrs map[string]string) {
	e.t.Helper()
	if err := e.ev.HandleEvent(context.Background(), AgentEvent{ServerID: server, Kind: kind, Attributes: attrs, Time: e.clock.Now()}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) hubEvents() []apiv1.AlertEventType {
	var out []apiv1.AlertEventType
	for {
		select {
		case ev := <-e.sub.C:
			out = append(out, ev.GetType())
		default:
			return out
		}
	}
}

func metricRule(metric, op string, threshold float64, forSec uint32) Rule {
	return Rule{Name: "r", Scope: Scope{All: true}, Enabled: true, SendResolved: true,
		Condition: Condition{Metric: &MetricCondition{Metric: metric, Operator: op, Threshold: threshold, ForSeconds: forSec}}}
}

type step struct {
	name    string
	advance time.Duration
	do      func(e *env)
	// Expected alert states (all alerts, insertion order) and the
	// cumulative notification kinds after the step.
	states []string
	notes  []string
	check  func(t *testing.T, e *env)
}

func TestEvaluator(t *testing.T) {
	cases := []struct {
		name  string
		setup func(e *env)
		steps []step
	}{
		{
			name: "cpu threshold with for duration fires, repeats not without interval, resolves",
			setup: func(e *env) {
				r := metricRule(MetricCPU, OpGT, 90, 60)
				r.ChannelIDs = []uuid.UUID{e.ch}
				e.rule = e.f.addRule(e.t, r)
			},
			steps: []step{
				{name: "below", do: func(e *env) { e.f.setCPU(e.server, e.clock.Now(), 50) }},
				{name: "breach starts pending", advance: 30 * time.Second, do: func(e *env) { e.f.setCPU(e.server, e.clock.Now(), 95) },
					states: []string{StatePending}},
				{name: "still pending", advance: 30 * time.Second, do: func(e *env) { e.f.setCPU(e.server, e.clock.Now(), 96) },
					states: []string{StatePending}},
				{name: "held 60s: firing", advance: 30 * time.Second, do: func(e *env) { e.f.setCPU(e.server, e.clock.Now(), 97) },
					states: []string{StateFiring}, notes: []string{MsgFiring},
					check: func(t *testing.T, e *env) {
						n := e.disp.last()
						if n.Data.Server != "web-1" || n.Data.Value != "97 %" || n.Data.Threshold != "90 %" ||
							n.Data.Link != "https://deck.example.org/servers/"+e.server.String() || !slices.Equal(n.ChannelIDs, []uuid.UUID{e.ch}) {
							t.Errorf("notification data = %+v", n)
						}
						a := e.f.alertsList()[0]
						if a.Value != 97 || a.FiringAt == nil || a.NotifyCount != 1 {
							t.Errorf("alert = %+v", a)
						}
					}},
				{name: "no repeat without interval", advance: time.Hour, do: func(e *env) { e.f.setCPU(e.server, e.clock.Now(), 99) },
					states: []string{StateFiring}, notes: []string{MsgFiring}},
				{name: "recovers: resolved", advance: 30 * time.Second, do: func(e *env) { e.f.setCPU(e.server, e.clock.Now(), 10) },
					states: []string{StateResolved}, notes: []string{MsgFiring, MsgResolved},
					check: func(t *testing.T, e *env) {
						if got := e.disp.last().Data.Duration; got == "" {
							t.Error("resolved notification without duration")
						}
						want := []apiv1.AlertEventType{apiv1.AlertEventType_ALERT_EVENT_TYPE_PENDING,
							apiv1.AlertEventType_ALERT_EVENT_TYPE_FIRING, apiv1.AlertEventType_ALERT_EVENT_TYPE_RESOLVED}
						if got := e.hubEvents(); !slices.Equal(got, want) {
							t.Errorf("hub events = %v, want %v", got, want)
						}
					}},
				{name: "new breach is a new alert", advance: 30 * time.Second, do: func(e *env) { e.f.setCPU(e.server, e.clock.Now(), 99) },
					states: []string{StateResolved, StatePending}, notes: []string{MsgFiring, MsgResolved}},
			},
		},
		{
			name: "pending alert that clears is deleted without notification",
			setup: func(e *env) {
				r := metricRule(MetricCPU, OpGTE, 80, 300)
				r.ChannelIDs = []uuid.UUID{e.ch}
				e.rule = e.f.addRule(e.t, r)
			},
			steps: []step{
				{do: func(e *env) { e.f.setCPU(e.server, e.clock.Now(), 80) }, states: []string{StatePending}},
				{advance: 30 * time.Second, do: func(e *env) { e.f.setCPU(e.server, e.clock.Now(), 79.9) }, states: nil,
					check: func(t *testing.T, e *env) {
						want := []apiv1.AlertEventType{apiv1.AlertEventType_ALERT_EVENT_TYPE_PENDING, apiv1.AlertEventType_ALERT_EVENT_TYPE_CLEARED}
						if got := e.hubEvents(); !slices.Equal(got, want) {
							t.Errorf("hub events = %v, want %v", got, want)
						}
					}},
			},
		},
		{
			name: "for 0 fires immediately; send_resolved false",
			setup: func(e *env) {
				r := metricRule(MetricMemUsedPercent, OpGT, 50, 0)
				r.SendResolved = false
				r.ChannelIDs = []uuid.UUID{e.ch}
				e.rule = e.f.addRule(e.t, r)
			},
			steps: []step{
				{do: func(e *env) {
					e.f.metrics[e.server] = sqlc.AlertLatestMetricsRow{ServerID: e.server, Bucket: e.clock.Now(), MemTotal: 1000, MemUsed: 600}
				}, states: []string{StateFiring}, notes: []string{MsgFiring}},
				{advance: 30 * time.Second, do: func(e *env) {
					e.f.metrics[e.server] = sqlc.AlertLatestMetricsRow{ServerID: e.server, Bucket: e.clock.Now(), MemTotal: 1000, MemUsed: 400}
				}, states: []string{StateResolved}, notes: []string{MsgFiring}},
			},
		},
		{
			name: "repeat interval re-notifies until acknowledged",
			setup: func(e *env) {
				r := metricRule(MetricCPU, OpGT, 90, 0)
				r.RepeatInterval = 10 * time.Minute
				r.ChannelIDs = []uuid.UUID{e.ch}
				e.rule = e.f.addRule(e.t, r)
			},
			steps: []step{
				{do: func(e *env) { e.f.setCPU(e.server, e.clock.Now(), 95) }, states: []string{StateFiring}, notes: []string{MsgFiring}},
				{advance: 9 * time.Minute, do: func(e *env) { e.f.setCPU(e.server, e.clock.Now(), 95) }, notes: []string{MsgFiring},
					states: []string{StateFiring}},
				{advance: time.Minute, do: func(e *env) { e.f.setCPU(e.server, e.clock.Now(), 95) }, notes: []string{MsgFiring, MsgRepeat},
					states: []string{StateFiring}},
				{name: "acknowledged", advance: 10 * time.Minute, do: func(e *env) {
					e.f.setCPU(e.server, e.clock.Now(), 95)
					now := e.clock.Now()
					e.f.alerts[e.f.order[0]].AcknowledgedAt = &now
				}, notes: []string{MsgFiring, MsgRepeat}, states: []string{StateFiring}},
			},
		},
		{
			name: "silence suppresses; notification follows when it ends",
			setup: func(e *env) {
				r := metricRule(MetricCPU, OpGT, 90, 0)
				r.ChannelIDs = []uuid.UUID{e.ch}
				e.rule = e.f.addRule(e.t, r)
				e.f.silences = append(e.f.silences, sqlc.AlertSilence{ID: uuid.New(), ServerID: uuid.NullUUID{UUID: e.server, Valid: true},
					StartsAt: e.clock.Now().Add(-time.Minute), EndsAt: e.clock.Now().Add(5 * time.Minute)})
			},
			steps: []step{
				{do: func(e *env) { e.f.setCPU(e.server, e.clock.Now(), 95) }, states: []string{StateFiring},
					check: func(t *testing.T, e *env) {
						if a := e.f.alertsList()[0]; !a.Suppressed || a.LastNotifiedAt != nil {
							t.Errorf("alert = %+v, want suppressed without notification", a)
						}
					}},
				{advance: 5 * time.Minute, do: func(e *env) { e.f.setCPU(e.server, e.clock.Now(), 95) }, states: []string{StateFiring},
					notes: []string{MsgFiring},
					check: func(t *testing.T, e *env) {
						if a := e.f.alertsList()[0]; a.Suppressed {
							t.Error("still suppressed after the silence ended")
						}
					}},
			},
		},
		{
			name: "silence of another rule does not suppress",
			setup: func(e *env) {
				r := metricRule(MetricCPU, OpGT, 90, 0)
				r.ChannelIDs = []uuid.UUID{e.ch}
				e.rule = e.f.addRule(e.t, r)
				e.f.silences = append(e.f.silences, sqlc.AlertSilence{ID: uuid.New(), RuleID: uuid.NullUUID{UUID: uuid.New(), Valid: true},
					ServerID: uuid.NullUUID{UUID: e.server, Valid: true}, StartsAt: e.clock.Now().Add(-time.Minute), EndsAt: e.clock.Now().Add(time.Hour)})
			},
			steps: []step{
				{do: func(e *env) { e.f.setCPU(e.server, e.clock.Now(), 95) }, states: []string{StateFiring}, notes: []string{MsgFiring}},
			},
		},
		{
			name: "maintenance window suppresses",
			setup: func(e *env) {
				r := metricRule(MetricCPU, OpGT, 90, 0)
				r.ChannelIDs = []uuid.UUID{e.ch}
				e.rule = e.f.addRule(e.t, r)
				e.maint[e.server] = e.clock.Now().Add(10 * time.Minute)
			},
			steps: []step{
				{do: func(e *env) { e.f.setCPU(e.server, e.clock.Now(), 95) }, states: []string{StateFiring}},
				{name: "resolves silently during maintenance", advance: time.Minute, do: func(e *env) { e.f.setCPU(e.server, e.clock.Now(), 5) },
					states: []string{StateResolved}},
			},
		},
		{
			name: "planned reboot in progress suppresses server_offline only",
			setup: func(e *env) {
				off := Rule{Name: "offline", Scope: Scope{ServerIDs: []uuid.UUID{e.server}}, Enabled: true, SendResolved: true,
					ChannelIDs: []uuid.UUID{e.ch}, Condition: Condition{Offline: &OfflineCondition{ForSeconds: 0}}}
				e.rule = e.f.addRule(e.t, off)
				// An event rule of the same server is not suppressed by the reboot.
				ev := Rule{Name: "failed unit", Scope: Scope{ServerIDs: []uuid.UUID{e.server}}, Enabled: true,
					ChannelIDs: []uuid.UUID{e.ch}, Condition: Condition{UnitFailed: &UnitFailedCondition{Patterns: []string{"nginx.service"}}}}
				e.f.addRule(e.t, ev)
				e.f.setStatus(e.server, "offline", e.clock.Now())
				e.reboots[e.server] = e.clock.Now().Add(10 * time.Minute)
			},
			steps: []step{
				{name: "offline during the reboot: suppressed", advance: 61 * time.Second, states: []string{StateFiring},
					check: func(t *testing.T, e *env) {
						if a := e.f.alertsList()[0]; !a.Suppressed {
							t.Error("server_offline not suppressed during a planned reboot")
						}
					}},
				{name: "other rules still notify", do: func(e *env) {
					e.event(e.server, EventUnitFailed, map[string]string{EventAttrUnit: "nginx.service"})
				}, states: []string{StateFiring, StateFiring}, notes: []string{MsgFiring}},
				{name: "back online: resolved silently", advance: 30 * time.Second, do: func(e *env) {
					e.f.setStatus(e.server, "online", e.clock.Now())
					delete(e.reboots, e.server)
				}, states: []string{StateResolved, StateFiring}, notes: []string{MsgFiring}},
			},
		},
		{
			name: "planned reboot past its deadline fires",
			setup: func(e *env) {
				r := Rule{Name: "offline", Scope: Scope{ServerIDs: []uuid.UUID{e.server}}, Enabled: true, SendResolved: true,
					ChannelIDs: []uuid.UUID{e.ch}, Condition: Condition{Offline: &OfflineCondition{ForSeconds: 30}}}
				e.rule = e.f.addRule(e.t, r)
				e.f.setStatus(e.server, "offline", e.clock.Now())
				// scheduled time + reconnect timeout
				e.reboots[e.server] = e.clock.Now().Add(90 * time.Second)
			},
			steps: []step{
				{name: "within the reboot window", advance: 61 * time.Second, states: []string{StateFiring}},
				{name: "deadline passed, still offline: notified", advance: 30 * time.Second, states: []string{StateFiring},
					notes: []string{MsgFiring},
					check: func(t *testing.T, e *env) {
						if a := e.f.alertsList()[0]; a.Suppressed {
							t.Error("alert still suppressed after the reboot deadline")
						}
					}},
			},
		},
		{
			name: "server offline without planned reboot fires",
			setup: func(e *env) {
				r := Rule{Name: "offline", Scope: Scope{ServerIDs: []uuid.UUID{e.server}}, Enabled: true,
					ChannelIDs: []uuid.UUID{e.ch}, Condition: Condition{Offline: &OfflineCondition{ForSeconds: 0}}}
				e.rule = e.f.addRule(e.t, r)
				e.f.setStatus(e.server, "offline", e.clock.Now())
				e.reboots[e.other] = e.clock.Now().Add(time.Hour) // another server reboots
			},
			steps: []step{
				{name: "fires", advance: 61 * time.Second, states: []string{StateFiring}, notes: []string{MsgFiring}},
			},
		},
		{
			name: "server offline honors startup grace and for duration",
			setup: func(e *env) {
				r := Rule{Name: "offline", Scope: Scope{ServerIDs: []uuid.UUID{e.server}}, Enabled: true, SendResolved: true,
					Severity: SeverityCritical, ChannelIDs: []uuid.UUID{e.ch},
					Condition: Condition{Offline: &OfflineCondition{ForSeconds: 120}}}
				e.rule = e.f.addRule(e.t, r)
				// Offline since long before the panel (re)started.
				e.f.setStatus(e.server, "offline", e.clock.Now().Add(-time.Hour))
				e.f.setStatus(e.other, "offline", e.clock.Now().Add(-time.Hour)) // out of scope
			},
			steps: []step{
				{name: "within startup grace", states: nil},
				{name: "after grace: pending since start", advance: 61 * time.Second, states: []string{StatePending},
					check: func(t *testing.T, e *env) {
						if a := e.f.alertsList()[0]; !a.StartedAt.Equal(e.ev.start) {
							t.Errorf("started_at = %v, want evaluator start %v", a.StartedAt, e.ev.start)
						}
					}},
				{name: "offline 2 min since start", advance: 60 * time.Second, states: []string{StateFiring}, notes: []string{MsgFiring},
					check: func(t *testing.T, e *env) {
						if got := e.disp.last().Data.SeverityText; got != "Kritisch" {
							t.Errorf("severity text = %q", got)
						}
					}},
				{name: "back online", advance: 30 * time.Second, do: func(e *env) { e.f.setStatus(e.server, "online", e.clock.Now()) },
					states: []string{StateResolved}, notes: []string{MsgFiring, MsgResolved}},
			},
		},
		{
			name: "disk any mount alerts per filesystem",
			setup: func(e *env) {
				r := metricRule(MetricDiskUsedPercent, OpGT, 90, 0)
				r.ChannelIDs = []uuid.UUID{e.ch}
				e.rule = e.f.addRule(e.t, r)
			},
			steps: []step{
				{do: func(e *env) {
					now := e.clock.Now()
					e.f.disks = []sqlc.AlertLatestDiskUsageRow{
						{ServerID: e.server, Mountpoint: "/", Time: now, UsedPercent: 95},
						{ServerID: e.server, Mountpoint: "/var", Time: now, UsedPercent: 91},
						{ServerID: e.server, Mountpoint: "/boot", Time: now, UsedPercent: 20},
					}
				}, states: []string{StateFiring, StateFiring}, notes: []string{MsgFiring, MsgFiring},
					check: func(t *testing.T, e *env) {
						var mounts []string
						for _, n := range e.disp.notes {
							mounts = append(mounts, n.Data.Mountpoint)
						}
						slices.Sort(mounts)
						if !slices.Equal(mounts, []string{"/", "/var"}) {
							t.Errorf("mounts = %v", mounts)
						}
					}},
				{name: "/var recovers", advance: 30 * time.Second, do: func(e *env) {
					now := e.clock.Now()
					e.f.disks = []sqlc.AlertLatestDiskUsageRow{
						{ServerID: e.server, Mountpoint: "/", Time: now, UsedPercent: 96},
						{ServerID: e.server, Mountpoint: "/var", Time: now, UsedPercent: 50},
					}
				}, states: []string{StateFiring, StateResolved}, notes: []string{MsgFiring, MsgFiring, MsgResolved},
					check: func(t *testing.T, e *env) {
						open := 0
						for _, a := range e.f.alertsList() {
							if a.State == StateFiring {
								open++
								if detail(&a, "mountpoint") != "/" {
									t.Errorf("open alert for %q", detail(&a, "mountpoint"))
								}
							}
						}
						if open != 1 {
							t.Errorf("open = %d", open)
						}
					}},
			},
		},
		{
			name: "disk specific mountpoint ignores other filesystems",
			setup: func(e *env) {
				r := metricRule(MetricDiskUsedPercent, OpGT, 90, 0)
				r.Condition.Metric.Mountpoint = "/data"
				e.rule = e.f.addRule(e.t, r)
			},
			steps: []step{
				{do: func(e *env) {
					e.f.disks = []sqlc.AlertLatestDiskUsageRow{{ServerID: e.server, Mountpoint: "/", Time: e.clock.Now(), UsedPercent: 99}}
				}, states: nil},
				{advance: 30 * time.Second, do: func(e *env) {
					e.f.disks = []sqlc.AlertLatestDiskUsageRow{{ServerID: e.server, Mountpoint: "/data", Time: e.clock.Now(), UsedPercent: 99}}
				}, states: []string{StateFiring}},
			},
		},
		{
			name: "load per cpu, swap and network",
			setup: func(e *env) {
				e.f.addRule(e.t, metricRule(MetricLoad1PerCPU, OpGT, 1.5, 0))
				e.f.addRule(e.t, metricRule(MetricSwapUsedPercent, OpGTE, 50, 0))
				e.f.addRule(e.t, metricRule(MetricNetRx, OpGT, 1e6, 0))
				e.f.addRule(e.t, metricRule(MetricNetTx, OpLT, 10, 0))
			},
			steps: []step{
				{do: func(e *env) {
					now := e.clock.Now()
					// web-1 (4 CPUs): load 8 -> 2 per CPU; swap 60 %; rx 2 MB/s; tx 100 B/s.
					e.f.metrics[e.server] = sqlc.AlertLatestMetricsRow{ServerID: e.server, Bucket: now, Load1: 8, MemTotal: 1,
						SwapTotal: 100, SwapUsed: 60, NetRx: 2e6, NetTx: 100}
					// db-1 (2 CPUs): load 2 -> 1 per CPU; no swap (0 %); tx 5 B/s.
					e.f.metrics[e.other] = sqlc.AlertLatestMetricsRow{ServerID: e.other, Bucket: now, Load1: 2, MemTotal: 1, NetTx: 5}
				}, states: []string{StateFiring, StateFiring, StateFiring, StateFiring},
					check: func(t *testing.T, e *env) {
						var load *sqlc.Alert
						for _, a := range e.f.alertsList() {
							if a.Value == 2 {
								load = &a
							}
						}
						if load == nil || load.ServerID != e.server {
							t.Errorf("load alert missing: %+v", e.f.alertsList())
						}
					}},
			},
		},
		{
			name: "unknown data keeps firing alerts and clears pending ones",
			setup: func(e *env) {
				e.rule = e.f.addRule(e.t, metricRule(MetricLoad1PerCPU, OpGT, 1, 0))
				e.f.addRule(e.t, metricRule(MetricCPU, OpGT, 50, 600))
			},
			steps: []step{
				{do: func(e *env) {
					e.f.metrics[e.server] = sqlc.AlertLatestMetricsRow{ServerID: e.server, Bucket: e.clock.Now(), Load1: 10, Cpu: 99, MemTotal: 1}
				}, states: []string{StateFiring, StatePending}},
				{name: "metrics stale", advance: 10 * time.Minute, states: []string{StateFiring}},
				{name: "cpu count unknown", advance: 30 * time.Second, do: func(e *env) {
					e.f.servers[0].CpuCount = 0
					e.f.metrics[e.server] = sqlc.AlertLatestMetricsRow{ServerID: e.server, Bucket: e.clock.Now(), Load1: 0, MemTotal: 1}
				}, states: []string{StateFiring}},
			},
		},
		{
			name: "label scope and disabling the rule",
			setup: func(e *env) {
				r := metricRule(MetricCPU, OpGT, 90, 0)
				r.Scope = Scope{Labels: map[string]string{"env": "dev"}}
				r.ChannelIDs = []uuid.UUID{e.ch}
				e.rule = e.f.addRule(e.t, r)
			},
			steps: []step{
				{do: func(e *env) {
					e.f.setCPU(e.server, e.clock.Now(), 99)
					e.f.setCPU(e.other, e.clock.Now(), 99)
				}, states: []string{StateFiring}, notes: []string{MsgFiring},
					check: func(t *testing.T, e *env) {
						if e.f.alertsList()[0].ServerID != e.other {
							t.Error("alert for a server out of scope")
						}
					}},
				{name: "disabled: resolved without notification", advance: 30 * time.Second, do: func(e *env) {
					e.f.setRuleEnabled(e.rule, false)
				}, states: []string{StateResolved}, notes: []string{MsgFiring}},
			},
		},
		{
			name: "cluster scope follows membership and roles",
			setup: func(e *env) {
				cl := uuid.New()
				r := metricRule(MetricCPU, OpGT, 90, 0)
				r.Scope = Scope{Cluster: &ClusterScope{ID: cl, Roles: []string{"web"}}}
				e.rule = e.f.addRule(e.t, r)
				e.f.members = []sqlc.ListAlertClusterMembersRow{{ClusterID: uuid.New(), ServerID: e.server, Roles: []string{"web"}}}
				e.clusterID = cl
			},
			steps: []step{
				{name: "member of another cluster only", do: func(e *env) {
					e.f.setCPU(e.server, e.clock.Now(), 99)
					e.f.setCPU(e.other, e.clock.Now(), 99)
				}},
				{name: "server added with role web", advance: 30 * time.Second, do: func(e *env) {
					e.f.setCPU(e.server, e.clock.Now(), 99)
					e.f.setCPU(e.other, e.clock.Now(), 99)
					e.f.members = append(e.f.members, sqlc.ListAlertClusterMembersRow{ClusterID: e.clusterID, ServerID: e.server, Roles: []string{"web"}})
				}, states: []string{StateFiring}, check: func(t *testing.T, e *env) {
					if e.f.alertsList()[0].ServerID != e.server {
						t.Error("alert for a server outside the cluster")
					}
				}},
				{name: "other added without the role", advance: 30 * time.Second, do: func(e *env) {
					e.f.setCPU(e.server, e.clock.Now(), 99)
					e.f.setCPU(e.other, e.clock.Now(), 99)
					e.f.members = append(e.f.members, sqlc.ListAlertClusterMembersRow{ClusterID: e.clusterID, ServerID: e.other, Roles: []string{"db"}})
				}, states: []string{StateFiring}},
				{name: "server removed from the cluster", advance: 30 * time.Second, do: func(e *env) {
					e.f.setCPU(e.server, e.clock.Now(), 99)
					e.f.setCPU(e.other, e.clock.Now(), 99)
					e.f.members = e.f.members[2:]
				}, states: []string{StateResolved}},
				{name: "cluster deleted matches nothing", advance: 30 * time.Second, do: func(e *env) {
					e.f.setCPU(e.server, e.clock.Now(), 99)
					e.f.setCPU(e.other, e.clock.Now(), 99)
					e.f.members = nil
				}, states: []string{StateResolved}},
			},
		},
		{
			name: "unit failed events fire, count, recover",
			setup: func(e *env) {
				r := Rule{Name: "units", Scope: Scope{All: true}, Enabled: true, SendResolved: true, ChannelIDs: []uuid.UUID{e.ch},
					Condition: Condition{UnitFailed: &UnitFailedCondition{Patterns: []string{"nginx*.service", "php-fpm@*.service"}}}}
				e.rule = e.f.addRule(e.t, r)
				e.tick()
			},
			steps: []step{
				{name: "non-matching unit", do: func(e *env) { e.event(e.server, EventUnitFailed, map[string]string{"unit": "cron.service"}) }},
				{name: "matching unit fires immediately", do: func(e *env) {
					e.event(e.server, EventUnitFailed, map[string]string{"unit": "nginx.service"})
				}, states: []string{StateFiring}, notes: []string{MsgFiring},
					check: func(t *testing.T, e *env) {
						if got := e.disp.last().Data.Unit; got != "nginx.service" {
							t.Errorf("unit = %q", got)
						}
					}},
				{name: "repeated event counts, no new notification", advance: time.Minute, do: func(e *env) {
					e.event(e.server, EventUnitFailed, map[string]string{"unit": "nginx.service"})
				}, states: []string{StateFiring}, notes: []string{MsgFiring},
					check: func(t *testing.T, e *env) {
						if v := e.f.alertsList()[0].Value; v != 2 {
							t.Errorf("value = %v, want 2", v)
						}
					}},
				{name: "second unit is a separate alert", do: func(e *env) {
					e.event(e.server, EventUnitFailed, map[string]string{"unit": "php-fpm@site.service"})
				}, states: []string{StateFiring, StateFiring}, notes: []string{MsgFiring, MsgFiring}},
				{name: "invalid unit name ignored", do: func(e *env) {
					e.event(e.server, EventUnitFailed, map[string]string{"unit": "nginx*.service"})
					e.event(e.server, EventUnitFailed, map[string]string{"unit": "nginx\n.service"})
				}, states: []string{StateFiring, StateFiring}, notes: []string{MsgFiring, MsgFiring}},
				{name: "unknown server ignored", do: func(e *env) {
					e.event(uuid.New(), EventUnitFailed, map[string]string{"unit": "nginx.service"})
				}, states: []string{StateFiring, StateFiring}, notes: []string{MsgFiring, MsgFiring}},
				{name: "recovered", do: func(e *env) { e.event(e.server, EventUnitRecovered, map[string]string{"unit": "nginx.service"}) },
					states: []string{StateResolved, StateFiring}, notes: []string{MsgFiring, MsgFiring, MsgResolved}},
				{name: "auto resolve after an hour", advance: time.Hour, do: func(e *env) { e.tick() },
					states: []string{StateResolved, StateResolved}, notes: []string{MsgFiring, MsgFiring, MsgResolved, MsgResolved}},
			},
		},
		{
			name: "agent event rule with custom auto resolve",
			setup: func(e *env) {
				r := Rule{Name: "dropped", Scope: Scope{ServerIDs: []uuid.UUID{e.server}}, Enabled: true, ChannelIDs: []uuid.UUID{e.ch},
					Condition: Condition{AgentEvent: &AgentEventCondition{Kind: "metrics_dropped", AutoResolveSeconds: 300}}}
				e.rule = e.f.addRule(e.t, r)
			},
			steps: []step{
				{name: "event before the first tick loads the snapshot", do: func(e *env) {
					e.event(e.server, "metrics_dropped", nil)
					e.event(e.other, "metrics_dropped", nil) // out of scope
				}, states: []string{StateFiring}, notes: []string{MsgFiring}},
				{advance: 4 * time.Minute, states: []string{StateFiring}, notes: []string{MsgFiring}},
				{advance: time.Minute, states: []string{StateResolved}, notes: []string{MsgFiring}},
			},
		},
		{
			name: "reboot required fires and reboot not required resolves",
			setup: func(e *env) {
				r := Rule{Name: "reboot", Scope: Scope{All: true}, Enabled: true, SendResolved: true, ChannelIDs: []uuid.UUID{e.ch},
					Condition: Condition{AgentEvent: &AgentEventCondition{Kind: EventRebootRequired}}}
				e.rule = e.f.addRule(e.t, r)
				e.f.addRule(e.t, Rule{Name: "other", Scope: Scope{All: true}, Enabled: true,
					Condition: Condition{AgentEvent: &AgentEventCondition{Kind: "metrics_dropped"}}})
				e.tick()
			},
			steps: []step{
				{name: "not required without alert is a no-op", do: func(e *env) { e.event(e.server, EventRebootNotRequired, nil) }},
				{name: "required fires", do: func(e *env) {
					e.event(e.server, EventRebootRequired, map[string]string{"reasons": "kernel", "truncated": "false"})
					e.event(e.other, EventRebootRequired, nil)
					e.event(e.server, "metrics_dropped", nil)
				}, states: []string{StateFiring, StateFiring, StateFiring}, notes: []string{MsgFiring, MsgFiring}},
				{name: "not required resolves only that server's reboot alert", do: func(e *env) {
					e.event(e.server, EventRebootNotRequired, nil)
				}, states: []string{StateResolved, StateFiring, StateFiring}, notes: []string{MsgFiring, MsgFiring, MsgResolved},
					check: func(t *testing.T, e *env) {
						for _, a := range e.f.alertsList() {
							if a.State == StateResolved && (a.ServerID != e.server || a.RuleID != e.rule) {
								t.Errorf("wrong alert resolved: %+v", a)
							}
						}
					}},
			},
		},
		{
			name:  "rule without channels never notifies",
			setup: func(e *env) { e.rule = e.f.addRule(e.t, metricRule(MetricCPU, OpGT, 1, 0)) },
			steps: []step{
				{do: func(e *env) { e.f.setCPU(e.server, e.clock.Now(), 50) }, states: []string{StateFiring},
					check: func(t *testing.T, e *env) {
						if a := e.f.alertsList()[0]; a.LastNotifiedAt != nil {
							t.Error("notified without channels")
						}
					}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			tc.setup(e)
			for i, s := range tc.steps {
				e.clock.Advance(s.advance)
				if s.do != nil {
					s.do(e)
				}
				if !strings.Contains(s.name, "auto resolve") {
					e.tick()
				}
				if got := e.f.states(); !slices.Equal(got, s.states) {
					t.Fatalf("step %d %q: states = %v, want %v", i, s.name, got, s.states)
				}
				if got := e.disp.kinds(); !slices.Equal(got, s.notes) {
					t.Fatalf("step %d %q: notifications = %v, want %v", i, s.name, got, s.notes)
				}
				if s.check != nil {
					s.check(t, e)
				}
			}
		})
	}
}

func TestEvaluatorCleanup(t *testing.T) {
	e := newEnv(t)
	e.rule = e.f.addRule(t, metricRule(MetricCPU, OpGT, 90, 0))
	old := e.clock.Now().Add(-100 * 24 * time.Hour)
	recent := e.clock.Now().Add(-time.Hour)
	for _, ts := range []time.Time{old, recent} {
		a, _ := e.f.InsertAlert(context.Background(), sqlc.InsertAlertParams{ID: uuid.New(), RuleID: e.rule, ServerID: e.server,
			Fingerprint: uuid.NewString(), State: StateFiring, StartedAt: ts, LastSeenAt: ts})
		e.f.alerts[a.ID].State, e.f.alerts[a.ID].ResolvedAt = StateResolved, &ts
	}
	e.tick()
	if n := len(e.f.alertsList()); n != 1 {
		t.Fatalf("alerts after cleanup = %d, want 1", n)
	}
}

func TestFingerprintStable(t *testing.T) {
	r, s := uuid.New(), uuid.New()
	tests := []struct {
		a, b string
		same bool
	}{
		{fingerprint(r, s, ""), fingerprint(r, s, ""), true},
		{fingerprint(r, s, "mount=/"), fingerprint(r, s, "mount=/var"), false},
		{fingerprint(r, s, ""), fingerprint(s, r, ""), false},
	}
	for i, tc := range tests {
		if (tc.a == tc.b) != tc.same || len(tc.a) != 32 {
			t.Errorf("case %d: %s vs %s", i, tc.a, tc.b)
		}
	}
}

func TestHandleEventPreservesAttributesAndFingerprints(t *testing.T) {
	e := newEnv(t)
	e.f.addRule(t, Rule{
		Name: "backup-failed", Scope: Scope{All: true}, Enabled: true, ChannelIDs: []uuid.UUID{e.ch},
		Condition: Condition{AgentEvent: &AgentEventCondition{Kind: KindBackupFailed}},
	})
	e.f.addRule(t, Rule{
		Name: "restart-loop", Scope: Scope{All: true}, Enabled: true, ChannelIDs: []uuid.UUID{e.ch},
		Condition: Condition{AgentEvent: &AgentEventCondition{Kind: KindContainerRestartLoop}},
	})
	e.f.addRule(t, Rule{
		Name: "reboot", Scope: Scope{All: true}, Enabled: true, ChannelIDs: []uuid.UUID{e.ch},
		Condition: Condition{AgentEvent: &AgentEventCondition{Kind: EventRebootRequired}},
	})
	e.f.addRule(t, Rule{
		Name: "units", Scope: Scope{All: true}, Enabled: true, ChannelIDs: []uuid.UUID{e.ch},
		Condition: Condition{UnitFailed: &UnitFailedCondition{Patterns: []string{"nginx.service"}}},
	})
	e.tick()

	// Two distinct backup jobs must not collide; repeated failure of same job
	// with a new run_id deduplicates and preserves the latest attributes.
	if err := e.ev.HandleEvent(context.Background(), AgentEvent{
		ServerID: e.server, Kind: KindBackupFailed, Message: "job1\x00failed",
		Attributes: map[string]string{"job_id": "j1", "job_name": "app\x00db", "run_id": "r1", "trigger": "schedule"},
		Time:       e.clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.ev.HandleEvent(context.Background(), AgentEvent{
		ServerID: e.server, Kind: KindBackupFailed, Message: "job1 again",
		Attributes: map[string]string{"job_id": "j1", "job_name": "appdb", "run_id": "r2", "trigger": "manual"},
		Time:       e.clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.ev.HandleEvent(context.Background(), AgentEvent{
		ServerID: e.server, Kind: KindBackupFailed, Message: "job2 failed",
		Attributes: map[string]string{"job_id": "j2", "job_name": "files", "run_id": "r3"},
		Time:       e.clock.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	// Two distinct containers must not collide; repeated loop with new restarts deduplicates.
	e.event(e.server, KindContainerRestartLoop, map[string]string{"container_id": "c1", "container_name": "web", "restarts": "5"})
	e.event(e.server, KindContainerRestartLoop, map[string]string{"container_id": "c1", "container_name": "web-new", "restarts": "6"})
	e.event(e.server, KindContainerRestartLoop, map[string]string{"container_id": "c2", "container_name": "api", "restarts": "5"})

	// Reboot required stays a single alert per server across reason changes.
	e.event(e.server, EventRebootRequired, map[string]string{"reasons": "kernel"})
	e.event(e.server, EventRebootRequired, map[string]string{"reasons": "kernel,libc"})

	// Unit failed preserves extra attributes alongside unit and message.
	e.event(e.server, EventUnitFailed, map[string]string{"unit": "nginx.service", "extra": "val\x00"})

	alerts := e.f.alertsList()
	if len(alerts) != 6 {
		t.Fatalf("alerts = %d, want 6 (%+v)", len(alerts), alerts)
	}
	byKey := map[string]sqlc.Alert{}
	for _, a := range alerts {
		switch {
		case detail(&a, "job_id") != "":
			byKey["job:"+detail(&a, "job_id")] = a
		case detail(&a, "container_id") != "":
			byKey["c:"+detail(&a, "container_id")] = a
		case detail(&a, "reasons") != "":
			byKey["reboot"] = a
		case detail(&a, "unit") != "":
			byKey["unit"] = a
		}
	}
	if a := byKey["job:j1"]; a.Value != 2 || detail(&a, "run_id") != "r2" || detail(&a, "job_name") != "appdb" {
		t.Fatalf("job j1 alert = %+v details=%s", a, a.Details)
	}
	if a := byKey["job:j2"]; a.Value != 1 || detail(&a, "job_name") != "files" {
		t.Fatalf("job j2 alert = %+v details=%s", a, a.Details)
	}
	if a := byKey["c:c1"]; a.Value != 2 || detail(&a, "restarts") != "6" || detail(&a, "container_name") != "web-new" {
		t.Fatalf("container c1 alert = %+v details=%s", a, a.Details)
	}
	if a := byKey["c:c2"]; a.Value != 1 || detail(&a, "container_name") != "api" {
		t.Fatalf("container c2 alert = %+v details=%s", a, a.Details)
	}
	if a := byKey["reboot"]; a.Value != 2 || detail(&a, "reasons") != "kernel,libc" {
		t.Fatalf("reboot alert = %+v details=%s", a, a.Details)
	}
	if a := byKey["unit"]; detail(&a, "extra") != "val" || detail(&a, "unit") != "nginx.service" {
		t.Fatalf("unit alert = %+v details=%s", a, a.Details)
	}
}

func TestEventFingerprintKeyDeterministic(t *testing.T) {
	a := eventFingerprintKey(map[string]string{"b": "2", "a": "1", "run_id": "x", "message": "m1"})
	b := eventFingerprintKey(map[string]string{"a": "1", "b": "2", "run_id": "y", "message": "m2"})
	if a != b || a == "" {
		t.Fatalf("expected equal keys: %q vs %q", a, b)
	}
	if eventFingerprintKey(map[string]string{"ab": "c"}) == eventFingerprintKey(map[string]string{"a": "bc"}) {
		t.Fatal("ambiguous key/value boundary collision")
	}
	if eventFingerprintKey(map[string]string{"job_name": "a"}) == eventFingerprintKey(map[string]string{"job_name": "b"}) {
		t.Fatal("job_name fallback should discriminate when job_id is absent")
	}
}

// TestEvaluatorMetrics checks the evaluation counters, the time of the last
// successful evaluation and the open alerts gauge.
func TestEvaluatorMetrics(t *testing.T) {
	tests := []struct {
		name      string
		fail      bool
		wantOK    float64
		wantError float64
		wantLast  bool
	}{
		{name: "successful evaluation", wantOK: 1, wantLast: true},
		{name: "failing evaluation", fail: true, wantError: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			m := telemetry.New()
			e.ev.d.Metrics = m
			if tt.fail {
				e.f.failRules = errors.New("database unavailable")
			}
			err := e.ev.Tick(context.Background())
			if (err != nil) != tt.fail {
				t.Fatalf("err = %v", err)
			}
			if got := testutil.ToFloat64(m.AlertEvaluations.WithLabelValues(telemetry.EvalOK)); got != tt.wantOK {
				t.Fatalf("ok = %v", got)
			}
			if got := testutil.ToFloat64(m.AlertEvaluations.WithLabelValues(telemetry.EvalError)); got != tt.wantError {
				t.Fatalf("error = %v", got)
			}
			if last := testutil.ToFloat64(m.AlertLastEvalSuccess); (last == float64(e.clock.Now().Unix())) != tt.wantLast {
				t.Fatalf("last success = %v", last)
			}
			if n := testutil.CollectAndCount(m.AlertEvaluationDuration, "zenitdeck_alert_evaluation_duration_seconds"); n != 1 {
				t.Fatalf("duration series = %d", n)
			}
		})
	}
	// Open alerts by state.
	e := newEnv(t)
	m := telemetry.New()
	e.ev.d.Metrics = m
	e.f.addRule(t, metricRule(MetricCPU, OpGT, 50, 60))
	e.f.setCPU(e.server, e.clock.Now(), 90)
	e.tick()
	if got := testutil.ToFloat64(m.AlertsOpen.WithLabelValues(StatePending)); got != 1 {
		t.Fatalf("pending = %v", got)
	}
}
