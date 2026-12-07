package drift

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// fakeSchedStore returns fixed due clusters and members per cluster.
type fakeSchedStore struct {
	due        []uuid.UUID
	members    map[uuid.UUID][]sqlc.ListClusterMembersRow
	dueErr     error
	lastBefore time.Time
}

func (f *fakeSchedStore) ListClustersDueForDriftCheck(_ context.Context, before time.Time) ([]uuid.UUID, error) {
	f.lastBefore = before
	return f.due, f.dueErr
}

func (f *fakeSchedStore) ListClusterMembers(_ context.Context, id uuid.UUID) ([]sqlc.ListClusterMembersRow, error) {
	return f.members[id], nil
}

// fakeEnqueuer records enqueued jobs; keys in active are duplicates.
type fakeEnqueuer struct {
	active   map[string]bool
	enqueued []CheckPayload
	opts     []jobs.EnqueueOptions
}

func (f *fakeEnqueuer) Enqueue(_ context.Context, _ sqlc.DBTX, kind string, payload any, o jobs.EnqueueOptions) (jobs.Record, error) {
	if kind != KindCheck {
		return jobs.Record{}, errors.New("unexpected kind " + kind)
	}
	if f.active[o.DedupeKey] {
		return jobs.Record{}, &jobs.DuplicateError{ExistingID: uuid.New()}
	}
	f.enqueued = append(f.enqueued, payload.(CheckPayload))
	f.opts = append(f.opts, o)
	return jobs.Record{ID: uuid.New()}, nil
}

// nopDB satisfies sqlc.DBTX; the fake enqueuer never uses it.
type nopDB struct{ sqlc.DBTX }

func TestSchedulerEnqueueDue(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	online, offline, maint := uuid.New(), uuid.New(), uuid.New()
	future := now.Add(time.Hour)
	past := now.Add(-time.Hour)
	cA, cB, cC, cD := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	members := map[uuid.UUID][]sqlc.ListClusterMembersRow{
		cA: {{ServerID: online}, {ServerID: offline}},                           // one available member
		cB: {{ServerID: offline}, {ServerID: maint, MaintenanceUntil: &future}}, // none available
		cC: {{ServerID: maint, MaintenanceUntil: &past}},                        // maintenance over
		cD: {{ServerID: online}},
	}
	tests := []struct {
		name     string
		interval time.Duration
		due      []uuid.UUID
		active   map[string]bool
		want     []uuid.UUID
	}{
		{name: "off", interval: 0, due: []uuid.UUID{cA}},
		{name: "nothing due", interval: 6 * time.Hour},
		{name: "available clusters only", interval: 6 * time.Hour, due: []uuid.UUID{cA, cB, cC}, want: []uuid.UUID{cA, cC}},
		{name: "active check is kept", interval: 6 * time.Hour, due: []uuid.UUID{cA, cD},
			active: map[string]bool{"drift.check:" + cA.String(): true}, want: []uuid.UUID{cD}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.CheckInterval.Duration = tt.interval
			host := &fakeHost{connected: map[uuid.UUID]bool{online: true, maint: true}}
			c, err := NewChecker(&fakeStore{}, host, DefaultRegistry(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			st := &fakeSchedStore{due: tt.due, members: members}
			enq := &fakeEnqueuer{active: tt.active}
			s, err := NewScheduler(c, SchedulerDeps{Store: st, Jobs: enq, DB: nopDB{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return now }})
			if err != nil {
				t.Fatal(err)
			}
			n, err := s.EnqueueDue(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if n != len(tt.want) || len(enq.enqueued) != len(tt.want) {
				t.Fatalf("enqueued %d (%+v), want %v", n, enq.enqueued, tt.want)
			}
			for i, id := range tt.want {
				p, o := enq.enqueued[i], enq.opts[i]
				if p.ClusterID != id || !p.SkipUnavailable || len(p.ItemIDs) != 0 || len(p.ServerIDs) != 0 {
					t.Fatalf("payload = %+v", p)
				}
				if o.DedupeKey != "drift.check:"+id.String() || o.CreatedBy != "system" || o.TargetID != id.String() {
					t.Fatalf("options = %+v", o)
				}
			}
			if tt.interval > 0 && !st.lastBefore.Equal(now.Add(-tt.interval)) {
				t.Fatalf("checked_before = %v", st.lastBefore)
			}
		})
	}
}

func TestSchedulerStoreError(t *testing.T) {
	c := newChecker(t, &fakeStore{}, &fakeHost{})
	s, err := NewScheduler(c, SchedulerDeps{Store: &fakeSchedStore{dueErr: errors.New("db down")}, Jobs: &fakeEnqueuer{}, DB: nopDB{},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnqueueDue(context.Background()); err == nil {
		t.Fatal("store error swallowed")
	}
}

func TestPollInterval(t *testing.T) {
	for _, tt := range []struct{ in, want time.Duration }{
		{5 * time.Minute, 75 * time.Second},
		{time.Minute, time.Minute},
		{time.Hour, 15 * time.Minute},
		{6 * time.Hour, time.Hour},
		{7 * 24 * time.Hour, time.Hour},
	} {
		if got := pollInterval(tt.in); got != tt.want {
			t.Errorf("pollInterval(%v) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

func TestCheckSkipUnavailable(t *testing.T) {
	cluster := uuid.New()
	online, offline, maint := uuid.New(), uuid.New(), uuid.New()
	now := time.Now()
	until := now.Add(time.Hour)
	item := sqlc.ClusterConfigItem{ID: uuid.New(), ClusterID: cluster, Name: "fwd", Kind: "sysctl", Version: 1,
		Spec: json.RawMessage(`{"values":{"net.ipv4.ip_forward":"1"}}`)}
	tests := []struct {
		name    string
		skip    bool
		want    CheckResult
		reports int
	}{
		{name: "manual check reports every member", skip: false, want: CheckResult{Checked: 3, InSync: 2, Errors: 1}, reports: 3},
		{name: "periodic check skips offline and maintenance", skip: true, want: CheckResult{Checked: 1, InSync: 1, Skipped: 2}, reports: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &fakeStore{
				items: []sqlc.ClusterConfigItem{item},
				members: []sqlc.ListClusterMembersRow{
					{ServerID: online, ServerName: "online"},
					{ServerID: offline, ServerName: "offline"},
					{ServerID: maint, ServerName: "maint", MaintenanceUntil: &until},
				},
				reports: map[[2]uuid.UUID]sqlc.UpsertDriftReportParams{},
			}
			host := &fakeHost{connected: map[uuid.UUID]bool{online: true, maint: true},
				sysctl: map[uuid.UUID]map[string]string{online: {"net.ipv4.ip_forward": "1"}, maint: {"net.ipv4.ip_forward": "1"}}}
			c := newChecker(t, st, host)
			c.now = func() time.Time { return now }
			res, err := c.Check(context.Background(), CheckPayload{ClusterID: cluster, SkipUnavailable: tt.skip}, "system", "", &nopOut{})
			if err != nil {
				t.Fatal(err)
			}
			if res != tt.want || len(st.reports) != tt.reports {
				t.Fatalf("result = %+v with %d reports, want %+v with %d", res, len(st.reports), tt.want, tt.reports)
			}
		})
	}
}

func TestConfigCheckInterval(t *testing.T) {
	for _, tt := range []struct {
		in      time.Duration
		wantErr bool
	}{
		{0, false},
		{time.Minute, true},
		{5 * time.Minute, false},
		{6 * time.Hour, false},
		{7 * 24 * time.Hour, false},
		{8 * 24 * time.Hour, true},
	} {
		c := DefaultConfig()
		c.CheckInterval.Duration = tt.in
		if err := c.Validate(); (err != nil) != tt.wantErr {
			t.Errorf("check_interval %v: err = %v", tt.in, err)
		}
	}
}
