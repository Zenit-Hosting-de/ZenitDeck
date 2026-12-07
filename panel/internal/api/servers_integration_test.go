package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func startDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, "postgres:16-alpine",
		postgres.WithDatabase("zenitdeck"), postgres.WithUsername("zenitdeck"), postgres.WithPassword("zenitdeck"),
		postgres.BasicWaitStrategies())
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	return pool
}

// fakeGateway records the envelopes of executed actions.
type fakeGateway struct {
	mu        sync.Mutex
	envelopes []*agentv1.ActionEnvelope
	// answer returns the agent's result for an envelope; nil waits for ctx.
	answer func(*agentv1.ActionEnvelope) *agentv1.ActionResult
}

func (f *fakeGateway) IsConnected(uuid.UUID) bool { return true }

func (f *fakeGateway) Capabilities(uuid.UUID) (*agentv1.Capabilities, bool) { return nil, false }

func (f *fakeGateway) Disconnect(uuid.UUID, string) {}

func (f *fakeGateway) Clock(uuid.UUID) (gateway.ClockStatus, bool) {
	return gateway.ClockStatus{Offset: 1500 * time.Millisecond, ActionsOK: true}, true
}

func (f *fakeGateway) Execute(ctx context.Context, r gateway.Request) (*agentv1.ActionResult, error) {
	env := &agentv1.ActionEnvelope{ActionId: uuid.NewString(), AgentId: r.AgentID.String(), RequestedBy: r.RequestedBy, AuditId: r.AuditID}
	r.Set(env)
	f.mu.Lock()
	f.envelopes = append(f.envelopes, env)
	f.mu.Unlock()
	if f.answer == nil {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return f.answer(env), nil
}

func (f *fakeGateway) last() *agentv1.ActionEnvelope {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.envelopes) == 0 {
		return nil
	}
	return f.envelopes[len(f.envelopes)-1]
}

func newTestHandler(t *testing.T, pool *pgxpool.Pool, gw AgentGateway) *ServerHandler {
	t.Helper()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	return NewServerHandler(pool, nil, gw, audit.New(pool, quiet), quiet, ServerOptions{
		PingTimeout: 300 * time.Millisecond, FreshMFAWindow: 5 * time.Minute,
	})
}

func createServer(t *testing.T, pool *pgxpool.Pool, name string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := sqlc.New(pool).CreateServer(context.Background(), sqlc.CreateServerParams{ID: id, Name: name, Inventory: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	return id
}

func operatorCtx() context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "op", Role: auth.RoleOperator, MFA: true, MFAAt: time.Now()})
}

// TestPingAuditID checks that the audit id sent in the signed envelope is
// the one stored in the audit entry of the ping, for every outcome.
func TestPingAuditID(t *testing.T) {
	pool := startDB(t)
	echo := func(env *agentv1.ActionEnvelope) *agentv1.ActionResult {
		return &agentv1.ActionResult{ActionId: env.GetActionId(), Status: agentv1.ResultStatus_RESULT_STATUS_OK,
			Result: &agentv1.ActionResult_Ping{Ping: &agentv1.PingResult{Payload: env.GetPing().GetPayload()}}}
	}
	failed := func(env *agentv1.ActionEnvelope) *agentv1.ActionResult {
		return &agentv1.ActionResult{ActionId: env.GetActionId(), Status: agentv1.ResultStatus_RESULT_STATUS_ERROR, Error: "bad\x00\xff"}
	}
	tests := []struct {
		name       string
		answer     func(*agentv1.ActionEnvelope) *agentv1.ActionResult
		wantCode   connect.Code
		wantResult string
	}{
		{"success", echo, 0, audit.ResultOK},
		{"timeout", nil, connect.CodeDeadlineExceeded, audit.ResultError},
		{"agent error", failed, connect.CodeInternal, audit.ResultError},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw := &fakeGateway{answer: tt.answer}
			h := newTestHandler(t, pool, gw)
			id := createServer(t, pool, fmt.Sprintf("ping-%d", i))
			_, err := h.PingServer(operatorCtx(), connect.NewRequest(&apiv1.PingServerRequest{Id: id.String()}))
			if connect.CodeOf(err) != tt.wantCode && (tt.wantCode != 0 || err != nil) {
				t.Fatalf("ping: %v, want %v", err, tt.wantCode)
			}
			env := gw.last()
			if env == nil || env.GetAuditId() == "" {
				t.Fatal("no audit id in the envelope")
			}
			var (
				raw    []byte
				result string
			)
			if err := pool.QueryRow(context.Background(),
				"SELECT details, result FROM audit_log WHERE action = 'server.ping' AND target_id = $1", id.String()).Scan(&raw, &result); err != nil {
				t.Fatal(err)
			}
			var d map[string]any
			if err := json.Unmarshal(raw, &d); err != nil {
				t.Fatal(err)
			}
			if d[audit.DetailAuditID] != env.GetAuditId() || result != tt.wantResult {
				t.Fatalf("audit entry %v/%s, envelope audit id %s", d, result, env.GetAuditId())
			}
		})
	}
	if broken, err := audit.New(pool, slog.New(slog.NewTextHandler(io.Discard, nil))).Verify(context.Background()); err != nil || broken != 0 {
		t.Fatalf("audit chain: %d %v", broken, err)
	}
}

// TestListServerEvents stores events and lists them newest first, bounded
// by limit, with the clock status of the gateway in GetServer.
func TestListServerEvents(t *testing.T) {
	pool := startDB(t)
	h := newTestHandler(t, pool, &fakeGateway{})
	id := createServer(t, pool, "events")
	store := gateway.NewEventStore(pool, 5)
	agentTime := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 8; i++ {
		ev := &agentv1.Event{Kind: "service_failed", Message: fmt.Sprintf("m%d", i), Attributes: map[string]string{"unit": "x.service"}, Time: timestamppb.New(agentTime)}
		if err := store.Store(context.Background(), id, time.Now(), ev); err != nil {
			t.Fatal(err)
		}
	}
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Role: auth.RoleReadonly, MFA: true})
	tests := []struct {
		name     string
		id       string
		limit    uint32
		want     []string
		wantCode connect.Code
	}{
		{"default limit keeps the newest 5", id.String(), 0, []string{"m7", "m6", "m5", "m4", "m3"}, 0},
		{"limit", id.String(), 2, []string{"m7", "m6"}, 0},
		{"limit above maximum", id.String(), 1 << 30, []string{"m7", "m6", "m5", "m4", "m3"}, 0},
		{"unknown server", uuid.NewString(), 0, nil, connect.CodeNotFound},
		{"invalid id", "x", 0, nil, connect.CodeInvalidArgument},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := h.ListServerEvents(ctx, connect.NewRequest(&apiv1.ListServerEventsRequest{Id: tt.id, Limit: tt.limit}))
			if tt.wantCode != 0 {
				if connect.CodeOf(err) != tt.wantCode {
					t.Fatalf("err %v, want %v", err, tt.wantCode)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, e := range res.Msg.GetEvents() {
				got = append(got, e.GetMessage())
				if e.GetKind() != "service_failed" || e.GetAttributes()["unit"] != "x.service" || !e.GetAgentTime().AsTime().Equal(agentTime) || e.GetTime() == nil {
					t.Fatalf("event %v", e)
				}
			}
			if fmt.Sprint(got) != fmt.Sprint(tt.want) {
				t.Fatalf("events %v, want %v", got, tt.want)
			}
		})
	}

	got, err := h.GetServer(ctx, connect.NewRequest(&apiv1.GetServerRequest{Id: id.String()}))
	if err != nil {
		t.Fatal(err)
	}
	if s := got.Msg.GetServer(); s.GetClockOffsetMs() != 1500 || !s.GetActionsClockOk() || s.GetCertificate() != nil {
		t.Fatalf("server %v", s)
	}
}

// TestRevokeAgentCertificatesHandler checks the revocation rules without the
// gateway: confirm name, fresh second factor, one audit entry each.
func TestRevokeAgentCertificatesHandler(t *testing.T) {
	pool := startDB(t)
	h := newTestHandler(t, pool, &fakeGateway{})
	q := sqlc.New(pool)
	id := createServer(t, pool, "victim")
	if err := q.InsertAgentCert(context.Background(), sqlc.InsertAgentCertParams{Serial: "s1", AgentID: id, AgentKind: "node", NotAfter: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	admin := func(mfaAt time.Time) context.Context {
		return auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "root", Role: auth.RoleAdmin, MFA: true, MFAAt: mfaAt})
	}
	tests := []struct {
		name        string
		ctx         context.Context
		confirm     string
		wantCode    connect.Code
		wantRevoked uint32
		wantAudit   string
	}{
		{"stale second factor", admin(time.Now().Add(-time.Hour)), "victim", connect.CodePermissionDenied, 0, audit.ResultDenied},
		{"wrong name", admin(time.Now()), "Victim", connect.CodeFailedPrecondition, 0, audit.ResultDenied},
		{"success", admin(time.Now()), "victim", 0, 1, audit.ResultOK},
		{"again: nothing left to revoke", admin(time.Now()), "victim", 0, 0, audit.ResultOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := h.RevokeAgentCertificates(tt.ctx, connect.NewRequest(&apiv1.RevokeAgentCertificatesRequest{Id: id.String(), ConfirmName: tt.confirm}))
			if tt.wantCode != 0 {
				if connect.CodeOf(err) != tt.wantCode {
					t.Fatalf("err %v, want %v", err, tt.wantCode)
				}
			} else if err != nil || res.Msg.GetRevoked() != tt.wantRevoked {
				t.Fatalf("revoke: %v %v", res, err)
			}
			var result string
			if err := pool.QueryRow(context.Background(), "SELECT result FROM audit_log WHERE action = 'agent.cert_revoke' ORDER BY id DESC LIMIT 1").Scan(&result); err != nil || result != tt.wantAudit {
				t.Fatalf("audit result %q %v, want %q", result, err, tt.wantAudit)
			}
		})
	}
	if _, err := q.GetServer(context.Background(), id); err != nil {
		t.Fatalf("server removed: %v", err)
	}
	if _, err := q.ActiveAgentCert(context.Background(), id); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("active certificate left: %v", err)
	}
}

// TestDeleteServerCancelsQueuedJobs deletes a server with a scheduled
// install, a queued refresh and a running job: the queued ones are canceled
// in the delete transaction (audited count), never claimed afterwards, and
// the running one is left to the disconnect path.
func TestDeleteServerCancelsQueuedJobs(t *testing.T) {
	pool := startDB(t)
	ctx := context.Background()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	jcfg := jobs.DefaultConfig()
	jcfg.PollInterval.Duration = 100 * time.Millisecond
	jcfg.InstanceID = "delete-test"
	eng, err := jobs.New(pool, jcfg, quiet)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	claimed := map[uuid.UUID]bool{}
	for _, kind := range []string{"updates.install", "updates.refresh"} {
		if err := eng.Register(kind, func(_ context.Context, j *jobs.Job) (any, error) {
			mu.Lock()
			claimed[j.ID] = true
			mu.Unlock()
			return nil, nil
		}, jobs.KindOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	h := NewServerHandler(pool, nil, &fakeGateway{}, audit.New(pool, quiet), quiet, ServerOptions{
		PingTimeout: 300 * time.Millisecond, FreshMFAWindow: 5 * time.Minute, Jobs: eng,
	})
	srv := createServer(t, pool, "doomed")
	other := createServer(t, pool, "survivor")
	enqueue := func(kind string, target uuid.UUID, runAt time.Time) uuid.UUID {
		rec, err := eng.Enqueue(ctx, pool, kind, map[string]string{}, jobs.EnqueueOptions{
			RunAt: runAt, TargetKind: "server", TargetID: target.String(), CreatedBy: "op"})
		if err != nil {
			t.Fatal(err)
		}
		return rec.ID
	}
	scheduled := enqueue("updates.install", srv, time.Now().Add(2*time.Second))
	queued := enqueue("updates.refresh", srv, time.Time{})
	running := enqueue("updates.refresh", srv, time.Now().Add(time.Hour))
	if _, err := pool.Exec(ctx, `UPDATE jobs SET state = 'running', locked_by = 'elsewhere', locked_until = now() + interval '1 hour' WHERE id = $1`, running); err != nil {
		t.Fatal(err)
	}
	keep := enqueue("updates.refresh", other, time.Now().Add(time.Hour))

	admin := auth.WithPrincipal(ctx, auth.Principal{UserID: uuid.New(), Username: "admin", Role: auth.RoleAdmin, MFA: true, MFAAt: time.Now()})
	if _, err := h.DeleteServer(admin, connect.NewRequest(&apiv1.DeleteServerRequest{Id: srv.String(), ConfirmName: "doomed"})); err != nil {
		t.Fatal(err)
	}
	state := func(id uuid.UUID) jobs.Record {
		rec, err := eng.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	tests := []struct {
		name  string
		id    uuid.UUID
		state jobs.State
	}{
		{"scheduled install canceled", scheduled, jobs.StateCanceled},
		{"queued refresh canceled", queued, jobs.StateCanceled},
		{"running job left alone", running, jobs.StateRunning},
		{"other server untouched", keep, jobs.StateQueued},
	}
	for _, tt := range tests {
		rec := state(tt.id)
		if jobs.State(rec.State) != tt.state {
			t.Errorf("%s: state = %s", tt.name, rec.State)
		}
		if tt.state == jobs.StateCanceled && (rec.Error != "server deleted" || rec.CanceledBy != "admin" || rec.FinishedAt == nil) {
			t.Errorf("%s: record = %+v", tt.name, rec)
		}
	}
	var raw []byte
	if err := pool.QueryRow(ctx, "SELECT details FROM audit_log WHERE action = 'server.delete' AND target_id = $1 AND result = 'ok'",
		srv.String()).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var d map[string]any
	if err := json.Unmarshal(raw, &d); err != nil || d["canceled_jobs"] != float64(2) {
		t.Fatalf("audit details %s (%v)", raw, err)
	}
	evs, err := eng.Events(ctx, scheduled, 0, 10)
	if err != nil || len(evs) == 0 || evs[len(evs)-1].State != jobs.StateCanceled {
		t.Fatalf("events = %+v, %v", evs, err)
	}

	// Past the scheduled time the engine claims nothing of the deleted server.
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = eng.Run(rctx); close(done) }()
	time.Sleep(3 * time.Second)
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if claimed[scheduled] || claimed[queued] {
		t.Fatalf("a canceled job was claimed: %v", claimed)
	}
	if rec := state(scheduled); jobs.State(rec.State) != jobs.StateCanceled {
		t.Fatalf("scheduled install = %s", rec.State)
	}
}
