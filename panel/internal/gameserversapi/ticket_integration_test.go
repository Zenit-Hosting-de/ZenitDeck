package gameserversapi

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gameservers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// switchAgent is fakeAgent with a connection switch.
type switchAgent struct {
	*fakeAgent
	down atomic.Bool
}

func (a *switchAgent) IsConnected(uuid.UUID) bool { return !a.down.Load() }

func (a *switchAgent) Do(ctx context.Context, c gameservers.Call, act *agentv1.GameserverAction) (*agentv1.ActionResult, error) {
	if a.down.Load() {
		return nil, gameservers.ErrNotConnected
	}
	return a.fakeAgent.Do(ctx, c, act)
}

// flakyAudit forwards to the real audit log unless failing is set.
type flakyAudit struct {
	*audit.Logger
	failing atomic.Bool
}

func (f *flakyAudit) Write(ctx context.Context, e audit.Entry) error {
	if f.failing.Load() {
		return errors.New("audit log unavailable")
	}
	return f.Logger.Write(ctx, e)
}

func (f *flakyAudit) WriteTx(ctx context.Context, tx pgx.Tx, e audit.Entry) error {
	if f.failing.Load() {
		return errors.New("audit log unavailable")
	}
	return f.Logger.WriteTx(ctx, tx, e)
}

// TestIntegrationConsoleTicketGuards covers CreateConsoleTicket against a
// real registry: the ticket is issued only for an operable instance on a
// connected server, to a session (not an API token), bound to that session
// and client IP, and never without an audit record.
func TestIntegrationConsoleTicketGuards(t *testing.T) {
	pool := startDB(t)
	ctx := context.Background()
	log := quietLog()
	server := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO servers (id, name, status) VALUES ($1, 'game-1', 'online')`, server); err != nil {
		t.Fatal(err)
	}
	kek, err := crypto.NewKEK(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	engine, err := jobs.New(pool, jobs.DefaultConfig(), log) // not run: queued jobs stay queued
	if err != nil {
		t.Fatal(err)
	}
	agent := &switchAgent{fakeAgent: &fakeAgent{}}
	svc, err := gameservers.New(gameservers.Options{DB: pool, Agent: agent, Jobs: engine, JobGet: engine, Sealer: crypto.NewSealer(kek),
		Config: gameservers.DefaultConfig(), Log: log})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterJobs(engine); err != nil {
		t.Fatal(err)
	}
	al := &flakyAudit{Logger: audit.New(pool, log)}
	tickets := NewTicketStore(svc.Config().Console)
	var token atomic.Value
	token.Store("session-token")
	api, err := New(Options{Service: svc, Servers: sqlc.New(pool), Audit: al, Tickets: tickets,
		SessionToken: func(context.Context) string { return token.Load().(string) }, FreshMFAWindow: 5 * time.Minute, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	userID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, username, password_hash, role) VALUES ($1, 'alice', 'x', 'operator')`, userID); err != nil {
		t.Fatal(err)
	}
	op := auth.WithPrincipal(ctx, auth.Principal{UserID: userID, Username: "alice", Role: auth.RoleOperator, MFA: true, MFAAt: time.Now()})

	// Instances: installed (operable) and installing (not operable).
	q := sqlc.New(pool)
	mk := func(name, state string) uuid.UUID {
		t.Helper()
		row, err := q.InsertGameserverInstance(ctx, sqlc.InsertGameserverInstanceParams{ID: uuid.New(), ServerID: server, Name: name,
			TemplateID: "minecraft-java", Settings: []byte(`{}`), SecretKeys: []string{}, Ports: []byte(`[]`), CreatedBy: "test"})
		if err != nil {
			t.Fatal(err)
		}
		var job uuid.NullUUID
		if state == gameservers.StateInstalling {
			// A live job keeps recoverStale from failing the instance.
			rec, err := engine.Enqueue(ctx, pool, gameservers.JobInstall, gameservers.InstallPayload{InstanceID: row.ID}, jobs.EnqueueOptions{TargetKind: "gameserver", TargetID: row.ID.String()})
			if err != nil {
				t.Fatal(err)
			}
			job = uuid.NullUUID{UUID: rec.ID, Valid: true}
		}
		if _, err := q.SetGameserverInstanceState(ctx, sqlc.SetGameserverInstanceStateParams{ID: row.ID, State: state, JobID: job}); err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	installed := mk("mc1", gameservers.StateInstalled)
	installing := mk("mc2", gameservers.StateInstalling)

	ticket := func(c context.Context, id uuid.UUID) (*apiv1.CreateGameserverConsoleTicketResponse, error) {
		r, err := api.CreateConsoleTicket(c, connect.NewRequest(&apiv1.CreateGameserverConsoleTicketRequest{Id: id.String(), TailLines: 50}))
		if err != nil {
			return nil, err
		}
		return r.Msg, nil
	}
	countAudit := func(result string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action = 'gameserver.console_ticket.create' AND result = $1`, result).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	t.Run("issued ticket is bound to the session, user and ip", func(t *testing.T) {
		c := web.WithClientIP(op, "192.0.2.10")
		r, err := ticket(c, installed)
		if err != nil {
			t.Fatal(err)
		}
		if r.GetPath() != ConsolePath || !r.GetExpiresAt().AsTime().After(time.Now()) {
			t.Fatalf("ticket %v", r)
		}
		good := RedeemCheck{SessionToken: "session-token", ClientIP: "192.0.2.10", UserID: userID, Path: ConsolePath}
		for _, bad := range []RedeemCheck{
			{SessionToken: "other-session", ClientIP: good.ClientIP, UserID: userID, Path: ConsolePath},
			{SessionToken: good.SessionToken, ClientIP: "192.0.2.11", UserID: userID, Path: ConsolePath},
		} {
			r, err := ticket(c, installed)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tickets.Redeem(r.GetTicket(), bad); !errors.Is(err, ErrTicketMismatch) {
				t.Fatalf("%+v: %v", bad, err)
			}
		}
		cl, err := tickets.Redeem(r.GetTicket(), good)
		if err != nil {
			t.Fatal(err)
		}
		if cl.InstanceID != installed || cl.ServerID != server || cl.InstanceName != "mc1" || cl.TailLines != 50 || cl.Role != auth.RoleOperator {
			t.Fatalf("claims %+v", cl)
		}
		if _, err := tickets.Redeem(r.GetTicket(), good); !errors.Is(err, ErrTicketInvalid) {
			t.Fatalf("second redeem: %v", err)
		}
	})

	tests := []struct {
		name  string
		setup func() (context.Context, uuid.UUID, func())
		code  connect.Code
	}{
		{"unknown instance", func() (context.Context, uuid.UUID, func()) { return op, uuid.New(), func() {} }, connect.CodeNotFound},
		{"instance not operable", func() (context.Context, uuid.UUID, func()) { return op, installing, func() {} }, connect.CodeFailedPrecondition},
		{"server not connected", func() (context.Context, uuid.UUID, func()) {
			agent.down.Store(true)
			return op, installed, func() { agent.down.Store(false) }
		}, connect.CodeUnavailable},
		{"no session (api token)", func() (context.Context, uuid.UUID, func()) {
			token.Store("")
			return op, installed, func() { token.Store("session-token") }
		}, connect.CodeUnauthenticated},
		{"readonly user", func() (context.Context, uuid.UUID, func()) {
			return auth.WithPrincipal(ctx, auth.Principal{UserID: userID, Username: "bob", Role: auth.RoleReadonly, MFA: true}), installed, func() {}
		}, connect.CodePermissionDenied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, id, undo := tt.setup()
			defer undo()
			before := countAudit("error") + countAudit("denied")
			if _, err := ticket(c, id); connect.CodeOf(err) != tt.code {
				t.Fatalf("err = %v, want %v", err, tt.code)
			}
			if got := countAudit("error") + countAudit("denied"); got != before+1 {
				t.Fatalf("refusal not audited (%d -> %d)", before, got)
			}
		})
	}

	t.Run("no ticket without an audit record", func(t *testing.T) {
		tickets.mu.Lock()
		before := len(tickets.tickets)
		tickets.mu.Unlock()
		al.failing.Store(true)
		_, err := ticket(op, installed)
		al.failing.Store(false)
		if connect.CodeOf(err) != connect.CodeInternal || !strings.Contains(err.Error(), "audit failed") {
			t.Fatalf("err = %v", err)
		}
		tickets.mu.Lock()
		after := len(tickets.tickets)
		tickets.mu.Unlock()
		if after != before {
			t.Fatalf("ticket kept although the audit failed (%d -> %d)", before, after)
		}
	})

	t.Run("per-user ticket limit", func(t *testing.T) {
		limited := NewTicketStore(gameservers.ConsoleConfig{TicketTTL: jobs.Duration{Duration: time.Minute}, MaxTickets: 10, MaxTicketsPerUser: 1})
		api2, err := New(Options{Service: svc, Servers: sqlc.New(pool), Audit: al, Tickets: limited,
			SessionToken: func(context.Context) string { return "session-token" }, FreshMFAWindow: 5 * time.Minute, Log: log})
		if err != nil {
			t.Fatal(err)
		}
		req := func() error {
			_, err := api2.CreateConsoleTicket(op, connect.NewRequest(&apiv1.CreateGameserverConsoleTicketRequest{Id: installed.String()}))
			return err
		}
		if err := req(); err != nil {
			t.Fatal(err)
		}
		if err := req(); connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("err = %v, want ResourceExhausted", err)
		}
	})
}

// TestIntegrationDeleteGuards: the dangerous delete checks fresh MFA before
// the confirmation name, the name before the state, and never queues a job
// or touches the instance when refused.
func TestIntegrationDeleteGuards(t *testing.T) {
	pool := startDB(t)
	ctx := context.Background()
	log := quietLog()
	server := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO servers (id, name, status) VALUES ($1, 'game-1', 'online')`, server); err != nil {
		t.Fatal(err)
	}
	kek, err := crypto.NewKEK(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	engine, err := jobs.New(pool, jobs.DefaultConfig(), log)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := gameservers.New(gameservers.Options{DB: pool, Agent: &fakeAgent{}, Jobs: engine, JobGet: engine, Sealer: crypto.NewSealer(kek),
		Config: gameservers.DefaultConfig(), Log: log})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterJobs(engine); err != nil {
		t.Fatal(err)
	}
	al := &flakyAudit{Logger: audit.New(pool, log)}
	api, err := New(Options{Service: svc, Servers: sqlc.New(pool), Audit: al, FreshMFAWindow: 5 * time.Minute, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	q := sqlc.New(pool)
	row, err := q.InsertGameserverInstance(ctx, sqlc.InsertGameserverInstanceParams{ID: uuid.New(), ServerID: server, Name: "mc1",
		TemplateID: "minecraft-java", Settings: []byte(`{}`), SecretKeys: []string{}, Ports: []byte(`[]`), CreatedBy: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.SetGameserverInstanceState(ctx, sqlc.SetGameserverInstanceStateParams{ID: row.ID, State: gameservers.StateInstalled}); err != nil {
		t.Fatal(err)
	}
	userID := uuid.New() // audit_log.actor_user_id references users
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, username, password_hash, role) VALUES ($1, 'alice', 'x', 'operator')`, userID); err != nil {
		t.Fatal(err)
	}
	fresh := auth.WithPrincipal(ctx, auth.Principal{UserID: userID, Username: "alice", Role: auth.RoleOperator, MFA: true, MFAAt: time.Now()})
	stale := auth.WithPrincipal(ctx, auth.Principal{UserID: userID, Username: "alice", Role: auth.RoleOperator, MFA: true, MFAAt: time.Now().Add(-time.Hour)})
	del := func(c context.Context, id uuid.UUID, name string) error {
		_, err := api.DeleteInstance(c, connect.NewRequest(&apiv1.DeleteGameserverInstanceRequest{Id: id.String(), ConfirmName: name, RemoveData: true}))
		return err
	}
	state := func() string {
		t.Helper()
		var st string
		if err := pool.QueryRow(ctx, `SELECT state FROM gameserver_instances WHERE id = $1`, row.ID).Scan(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	jobsQueued := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE kind = $1`, gameservers.JobUninstall).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	tests := []struct {
		name string
		ctx  context.Context
		id   uuid.UUID
		conf string
		code connect.Code
	}{
		// A stale session learns nothing about the name.
		{"stale mfa with the right name", stale, row.ID, "mc1", connect.CodePermissionDenied},
		{"stale mfa with a wrong name", stale, row.ID, "nope", connect.CodePermissionDenied},
		{"stale mfa for an unknown instance", stale, uuid.New(), "mc1", connect.CodePermissionDenied},
		{"wrong name", fresh, row.ID, "MC1", connect.CodeInvalidArgument},
		{"empty name", fresh, row.ID, "", connect.CodeInvalidArgument},
		{"unknown instance", fresh, uuid.New(), "mc1", connect.CodeNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := del(tt.ctx, tt.id, tt.conf); connect.CodeOf(err) != tt.code {
				t.Fatalf("err = %v, want %v", err, tt.code)
			}
			if state() != gameservers.StateInstalled || jobsQueued() != 0 {
				t.Fatalf("refused delete changed the instance (%s, %d jobs)", state(), jobsQueued())
			}
		})
	}
	t.Run("audit failure rolls the delete back", func(t *testing.T) {
		al.failing.Store(true)
		err := del(fresh, row.ID, "mc1")
		al.failing.Store(false)
		if err == nil {
			t.Fatal("delete succeeded without an audit record")
		}
		if state() != gameservers.StateInstalled || jobsQueued() != 0 {
			t.Fatalf("delete applied without audit (%s, %d jobs)", state(), jobsQueued())
		}
	})
	t.Run("fresh mfa and the exact name", func(t *testing.T) {
		if err := del(fresh, row.ID, "mc1"); err != nil {
			t.Fatal(err)
		}
		if state() != gameservers.StateUninstalling || jobsQueued() != 1 {
			t.Fatalf("state %s, %d jobs", state(), jobsQueued())
		}
		// A second delete while the first is queued.
		if err := del(fresh, row.ID, "mc1"); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("second delete: %v", err)
		}
	})
}
