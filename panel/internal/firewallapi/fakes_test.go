package firewallapi

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/firewall"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/updates"
)

func testConfig(t *testing.T) firewall.Config {
	t.Helper()
	cfg, err := firewall.DefaultConfig().WithAgentEndpoint("panel.example.com:8443")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// memStore implements firewall.Store and Store for tests without a database.
type memStore struct {
	mu      sync.Mutex
	servers map[uuid.UUID]sqlc.Server
	applies map[uuid.UUID]sqlc.FirewallApply
}

func newMemStore() *memStore {
	return &memStore{servers: map[uuid.UUID]sqlc.Server{}, applies: map[uuid.UUID]sqlc.FirewallApply{}}
}

func (s *memStore) GetServer(_ context.Context, id uuid.UUID) (sqlc.Server, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	srv, ok := s.servers[id]
	if !ok {
		return srv, pgx.ErrNoRows
	}
	return srv, nil
}
func (s *memStore) ListLabelsForServer(context.Context, uuid.UUID) ([]sqlc.ServerLabel, error) {
	return nil, nil
}
func (s *memStore) GetFirewallTemplateByName(context.Context, string) (sqlc.FirewallTemplate, error) {
	return sqlc.FirewallTemplate{}, pgx.ErrNoRows
}
func (s *memStore) GetFirewallApply(_ context.Context, id uuid.UUID) (sqlc.FirewallApply, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.applies[id]
	if !ok {
		return a, pgx.ErrNoRows
	}
	return a, nil
}
func (s *memStore) ListFirewallApplies(context.Context, sqlc.ListFirewallAppliesParams) ([]sqlc.FirewallApply, error) {
	return nil, nil
}
func (s *memStore) MarkFirewallApplyApplied(context.Context, sqlc.MarkFirewallApplyAppliedParams) (int64, error) {
	return 0, nil
}
func (s *memStore) SetFirewallApplyPrevious(context.Context, sqlc.SetFirewallApplyPreviousParams) error {
	return nil
}
func (s *memStore) FinishFirewallApply(context.Context, sqlc.FinishFirewallApplyParams) (int64, error) {
	return 0, nil
}
func (s *memStore) GetLatestConfirmedFirewallApply(context.Context, uuid.UUID) (sqlc.FirewallApply, error) {
	return sqlc.FirewallApply{}, pgx.ErrNoRows
}
func (s *memStore) ListFirewallTemplates(context.Context) ([]sqlc.FirewallTemplate, error) {
	return nil, nil
}
func (s *memStore) CountFirewallTemplates(context.Context) (int64, error) { return 0, nil }

// memAudit records entries.
type memAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
}

func (a *memAudit) Write(_ context.Context, e audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
	return nil
}
func (a *memAudit) WriteTx(ctx context.Context, _ pgx.Tx, e audit.Entry) error {
	return a.Write(ctx, e)
}

func (a *memAudit) last() audit.Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.entries) == 0 {
		return audit.Entry{}
	}
	return a.entries[len(a.entries)-1]
}

// simAgent is a minimal agent: applies become pending, a Disconnect is
// followed by a reconnect (published on conns), Confirm makes it permanent.
type simAgent struct {
	mu        sync.Mutex
	server    uuid.UUID
	connected bool
	conns     *updates.Connections
	managed   *firewall.Ruleset
	snapshot  *firewall.Ruleset
	pending   string
	applies   int
}

func (a *simAgent) IsConnected(id uuid.UUID) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.connected // any server: the integration test uses two
}

func (a *simAgent) Disconnect(id uuid.UUID, _ string) {
	a.mu.Lock()
	a.connected = false
	a.mu.Unlock()
	if a.conns != nil {
		a.conns.AgentDisconnected(id)
	}
	time.AfterFunc(20*time.Millisecond, func() {
		a.mu.Lock()
		a.connected = true
		a.mu.Unlock()
		if a.conns != nil {
			a.conns.AgentConnected(id)
		}
	})
}

func (a *simAgent) st() firewall.State {
	s := firewall.State{Backend: "nftables", Active: true, Managed: a.managed, PendingApplyID: a.pending}
	return s
}

func (a *simAgent) Get(context.Context, uuid.UUID) (firewall.State, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.connected {
		return firewall.State{}, firewall.ErrNotConnected
	}
	return a.st(), nil
}

func (a *simAgent) Plan(context.Context, uuid.UUID, firewall.Ruleset) (firewall.AgentPlan, error) {
	return firewall.AgentPlan{Backend: "nftables", Rendered: "table inet zenitdeck {}"}, nil
}

func (a *simAgent) Apply(_ context.Context, _ uuid.UUID, r firewall.ApplyRequest) (firewall.ApplyResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.applies++
	a.snapshot = a.managed
	rs := r.Ruleset
	a.managed, a.pending = &rs, r.ApplyID
	return firewall.ApplyResult{Backend: "nftables"}, nil
}

func (a *simAgent) Confirm(_ context.Context, _ uuid.UUID, applyID, _ string) (firewall.State, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.connected {
		return firewall.State{}, firewall.ErrNotConnected
	}
	if a.pending != applyID {
		return firewall.State{}, firewall.ErrRejected
	}
	a.pending = ""
	return a.st(), nil
}

func (a *simAgent) Rollback(_ context.Context, _ uuid.UUID, applyID, _ string) (firewall.State, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pending != applyID {
		return firewall.State{}, firewall.ErrRejected
	}
	a.managed, a.pending = a.snapshot, ""
	return a.st(), nil
}

func (a *simAgent) active() *firewall.Ruleset {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.managed
}
