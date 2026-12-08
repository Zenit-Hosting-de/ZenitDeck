package gameservers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/proto/gamecatalog"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func TestLastLinesEdgeCases(t *testing.T) {
	tests := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{"empty", "", 3, ""},
		{"fewer lines than n", "a\nb", 3, "a\nb"},
		{"exactly n", "a\nb\nc", 3, "a\nb\nc"},
		{"keeps the last n", "a\nb\nc\nd\ne", 2, "d\ne"},
		{"trailing newlines are dropped", "a\nb\nc\n\n", 2, "b\nc"},
		{"single line", "only", 1, "only"},
		{"blank lines inside are kept", "a\n\nb", 2, "\nb"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := lastLines(tt.in, tt.n); got != tt.want {
				t.Fatalf("lastLines(%q, %d) = %q, want %q", tt.in, tt.n, got, tt.want)
			}
		})
	}
}

// catalogService is a Service with the embedded catalog and no database,
// enough for the pure validation paths.
func catalogService(t *testing.T) *Service {
	t.Helper()
	cfg := DefaultConfig()
	cat, err := gamecatalog.Load("")
	if err != nil {
		t.Fatal(err)
	}
	return &Service{cfg: cfg, catalog: cat}
}

func TestValidateCreate(t *testing.T) {
	s := catalogService(t)
	eula := func(kv ...string) map[string]string {
		m := map[string]string{"eula": "true"}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	tests := []struct {
		name       string
		in         CreateInput
		wantErr    error
		wantPorts  []Port
		wantSecret []string
	}{
		{name: "minecraft defaults",
			in:        CreateInput{Name: "mc1", TemplateID: "minecraft-java", Settings: eula()},
			wantPorts: []Port{{Name: "game", Protocol: "tcp", Port: 25565}, {Name: "rcon", Protocol: "tcp", Port: 25575}}, wantSecret: []string{"rcon_password"}},
		{name: "custom ports",
			in:        CreateInput{Name: "mc2", TemplateID: "minecraft-java", Settings: eula("port", "25600", "rcon_port", "25601")},
			wantPorts: []Port{{Name: "game", Protocol: "tcp", Port: 25600}, {Name: "rcon", Protocol: "tcp", Port: 25601}}, wantSecret: []string{"rcon_password"}},
		{name: "valheim udp ports with query offset",
			in:        CreateInput{Name: "vh1", TemplateID: "valheim", Settings: map[string]string{}},
			wantPorts: nil, wantSecret: []string{"server_password"}},
		{name: "invalid instance name", in: CreateInput{Name: "Bad Name", TemplateID: "minecraft-java", Settings: eula()}, wantErr: ErrInvalid},
		{name: "unknown template", in: CreateInput{Name: "x1", TemplateID: "doom", Settings: eula()}, wantErr: ErrNotFound},
		{name: "unknown setting", in: CreateInput{Name: "x1", TemplateID: "minecraft-java", Settings: eula("no_such_key", "1")}, wantErr: ErrInvalid},
		{name: "missing required setting", in: CreateInput{Name: "x1", TemplateID: "minecraft-java", Settings: map[string]string{}}, wantErr: ErrInvalid},
		{name: "required enum with a wrong value", in: CreateInput{Name: "x1", TemplateID: "minecraft-java", Settings: map[string]string{"eula": "false"}}, wantErr: ErrInvalid},
		{name: "secret shorter than its minimum", in: CreateInput{Name: "x1", TemplateID: "minecraft-java", Settings: eula("rcon_password", "short")}, wantErr: ErrInvalid},
		{name: "secret with forbidden characters", in: CreateInput{Name: "x1", TemplateID: "minecraft-java", Settings: eula("rcon_password", "hunter2 hunter2")}, wantErr: ErrInvalid},
		{name: "port out of range (high)", in: CreateInput{Name: "x1", TemplateID: "minecraft-java", Settings: eula("port", "70000")}, wantErr: ErrInvalid},
		{name: "port out of range (zero)", in: CreateInput{Name: "x1", TemplateID: "minecraft-java", Settings: eula("port", "0")}, wantErr: ErrInvalid},
		{name: "port not a number", in: CreateInput{Name: "x1", TemplateID: "minecraft-java", Settings: eula("port", "http")}, wantErr: ErrInvalid},
		{name: "duplicated port and protocol", in: CreateInput{Name: "x1", TemplateID: "minecraft-java", Settings: eula("rcon_port", "25565")}, wantErr: ErrInvalid},
		{name: "invalid game version", in: CreateInput{Name: "x1", TemplateID: "minecraft-java", GameVersion: "1.21; rm -rf /", Settings: eula()}, wantErr: ErrInvalid},
		{name: "config injection", in: CreateInput{Name: "x1", TemplateID: "minecraft-java", Settings: eula("motd", "a\nenable-query=true")}, wantErr: ErrInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tpl, ports, pub, secrets, err := s.validateCreate(tt.in)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tpl.ID != tt.in.TemplateID {
				t.Fatalf("template = %s", tpl.ID)
			}
			if tt.wantPorts != nil && !slices.Equal(ports, tt.wantPorts) {
				t.Fatalf("ports = %+v, want %+v", ports, tt.wantPorts)
			}
			if len(ports) == 0 {
				t.Fatal("no ports resolved")
			}
			seen := map[string]bool{}
			for _, p := range ports {
				k := fmt.Sprintf("%s/%d", p.Protocol, p.Port)
				if seen[k] || p.Port == 0 {
					t.Fatalf("invalid or duplicate port %s in %+v", k, ports)
				}
				seen[k] = true
			}
			if !slices.Equal(secrets, tt.wantSecret) {
				t.Fatalf("secret keys = %v, want %v", secrets, tt.wantSecret)
			}
			for _, k := range secrets {
				if _, ok := pub[k]; ok {
					t.Fatalf("secret %s in the public settings %v", k, pub)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Database-backed guards (testcontainers)
// ---------------------------------------------------------------------------

func startDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx := context.Background()
	ctr, err := postgres.Run(ctx, "timescale/timescaledb:2.17.2-pg16",
		postgres.WithDatabase("zenitdeck"), postgres.WithUsername("zenitdeck"), postgres.WithPassword("zenitdeck"),
		postgres.BasicWaitStrategies(),
	)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Skipf("database container not available: %v", err)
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
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS, goose.WithAllowOutofOrder(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("migrations up: %v", err)
	}
	return pool
}

// recordingAgent answers every action with a stopped instance and records
// the operations it was asked to run.
type recordingAgent struct {
	mu  sync.Mutex
	ops []string
}

func (a *recordingAgent) IsConnected(uuid.UUID) bool { return true }

func (a *recordingAgent) Do(_ context.Context, _ Call, act *agentv1.GameserverAction) (*agentv1.ActionResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ops = append(a.ops, strings.TrimSpace(strings.SplitN(act.String(), ":", 2)[0]))
	return &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK,
		Result: &agentv1.ActionResult_GameserverInstance{GameserverInstance: &agentv1.GameserverInstance{
			State: agentv1.GameserverRunState_GAMESERVER_RUN_STATE_STOPPED}}}, nil
}

func (a *recordingAgent) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.ops)
}

const holdKind = "gameservers.test.hold"

type guardEnv struct {
	t      *testing.T
	ctx    context.Context
	pool   *pgxpool.Pool
	svc    *Service
	engine *jobs.Engine
	agent  *recordingAgent
	server uuid.UUID
	n      int
}

// newGuardEnv returns a Service on a fresh database. The jobs engine is not
// run, so queued jobs stay queued (a "running" operation).
func newGuardEnv(t *testing.T) *guardEnv {
	pool := startDB(t)
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO servers (id, name, status) VALUES ($1, 'game-1', 'online')`, server); err != nil {
		t.Fatal(err)
	}
	engine, err := jobs.New(pool, jobs.DefaultConfig(), log)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Register(holdKind, func(context.Context, *jobs.Job) (any, error) { return nil, nil }, jobs.KindOptions{}); err != nil {
		t.Fatal(err)
	}
	kek, err := crypto.NewKEK(bytes.Repeat([]byte{3}, 32))
	if err != nil {
		t.Fatal(err)
	}
	agent := &recordingAgent{}
	svc, err := New(Options{DB: pool, Agent: agent, Jobs: engine, JobGet: engine, Sealer: crypto.NewSealer(kek), Config: DefaultConfig(), Log: log})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterJobs(engine); err != nil {
		t.Fatal(err)
	}
	return &guardEnv{t: t, ctx: ctx, pool: pool, svc: svc, engine: engine, agent: agent, server: server}
}

// instance stores an instance in the given state. Transitional states get a
// queued job so recoverStale leaves them alone; liveJob=false gives them an
// ended job instead (a crashed operation).
func (e *guardEnv) instance(server uuid.UUID, template, state string, ports []Port, liveJob bool) Instance {
	e.t.Helper()
	e.n++
	q := sqlc.New(e.pool)
	row, err := q.InsertGameserverInstance(e.ctx, sqlc.InsertGameserverInstanceParams{
		ID: uuid.New(), ServerID: server, Name: fmt.Sprintf("gs%d", e.n), TemplateID: template,
		Settings: []byte(`{}`), SecretKeys: []string{}, Ports: portsJSON(ports), CreatedBy: "test",
	})
	if err != nil {
		e.t.Fatal(err)
	}
	var job uuid.NullUUID
	switch state {
	case StateInstalling, StateUpdating, StateUninstalling:
		rec, err := e.engine.Enqueue(e.ctx, e.pool, holdKind, nil, jobs.EnqueueOptions{TargetKind: "test", TargetID: row.ID.String()})
		if err != nil {
			e.t.Fatal(err)
		}
		if !liveJob {
			if _, err := e.engine.Cancel(e.ctx, rec.ID, "test"); err != nil {
				e.t.Fatal(err)
			}
		}
		job = uuid.NullUUID{UUID: rec.ID, Valid: true}
	}
	row, err = q.SetGameserverInstanceState(e.ctx, sqlc.SetGameserverInstanceStateParams{ID: row.ID, State: state, JobID: job})
	if err != nil {
		e.t.Fatal(err)
	}
	inst, err := decodeInstance(row)
	if err != nil {
		e.t.Fatal(err)
	}
	return inst
}

func (e *guardEnv) state(id uuid.UUID) string {
	e.t.Helper()
	inst, err := e.svc.Get(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return inst.State
}

func TestIntegrationCheckPorts(t *testing.T) {
	e := newGuardEnv(t)
	other := uuid.New()
	if _, err := e.pool.Exec(e.ctx, `INSERT INTO servers (id, name, status) VALUES ($1, 'game-2', 'online')`, other); err != nil {
		t.Fatal(err)
	}
	a := e.instance(e.server, "minecraft-java", StateInstalled, []Port{{Name: "game", Protocol: "tcp", Port: 25565}, {Name: "rcon", Protocol: "tcp", Port: 25575}}, true)
	e.instance(e.server, "valheim", StateInstalled, []Port{{Name: "game", Protocol: "udp", Port: 2456}}, true)
	e.instance(other, "minecraft-java", StateInstalled, []Port{{Name: "game", Protocol: "tcp", Port: 30000}}, true)
	q := sqlc.New(e.pool)

	tests := []struct {
		name    string
		server  uuid.UUID
		self    uuid.UUID
		ports   []Port
		wantErr error
	}{
		{"free port", e.server, uuid.Nil, []Port{{Protocol: "tcp", Port: 25600}}, nil},
		{"same port, other protocol", e.server, uuid.Nil, []Port{{Protocol: "udp", Port: 25565}}, nil},
		{"same udp port, tcp requested", e.server, uuid.Nil, []Port{{Protocol: "tcp", Port: 2456}}, nil},
		{"same port and protocol", e.server, uuid.Nil, []Port{{Protocol: "tcp", Port: 25565}}, ErrConflict},
		{"second port conflicts", e.server, uuid.Nil, []Port{{Protocol: "tcp", Port: 25600}, {Protocol: "tcp", Port: 25575}}, ErrConflict},
		{"same udp port and protocol", e.server, uuid.Nil, []Port{{Protocol: "udp", Port: 2456}}, ErrConflict},
		{"own ports are excluded", e.server, a.ID, []Port{{Protocol: "tcp", Port: 25565}, {Protocol: "tcp", Port: 25575}}, nil},
		{"self does not hide other instances", e.server, a.ID, []Port{{Protocol: "udp", Port: 2456}}, ErrConflict},
		{"port used on another server only", e.server, uuid.Nil, []Port{{Protocol: "tcp", Port: 30000}}, nil},
		{"port used on that other server", other, uuid.Nil, []Port{{Protocol: "tcp", Port: 30000}}, ErrConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkPorts(e.ctx, q, tt.server, tt.self, tt.ports)
			if tt.wantErr == nil && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestIntegrationStateGuards(t *testing.T) {
	e := newGuardEnv(t)
	mcPorts := []Port{{Name: "game", Protocol: "tcp", Port: 25565}}
	call := Call{RequestedBy: "alice"}
	by := Actor{Name: "alice"}

	type op struct {
		name string
		run  func(inst Instance) (string, error) // returns the state to expect afterwards ("" = unchanged)
	}
	ops := []op{
		{"control start", func(inst Instance) (string, error) {
			_, err := e.svc.Control(e.ctx, inst.ID, "start", call)
			return "", err
		}},
		{"console command", func(inst Instance) (string, error) {
			_, _, err := e.svc.ConsoleCommand(e.ctx, inst.ID, "list", call)
			return "", err
		}},
		{"queue update", func(inst Instance) (string, error) {
			_, _, err := e.svc.QueueUpdate(e.ctx, inst.ID, "", false, by, nil)
			return StateUpdating, err
		}},
		{"queue delete", func(inst Instance) (string, error) {
			_, _, err := e.svc.QueueDelete(e.ctx, inst.ID, inst.Name, false, by, nil)
			return StateUninstalling, err
		}},
	}
	// allowed lists the operations each state accepts. Transitional states
	// have a live (queued) job.
	tests := []struct {
		state   string
		allowed map[string]bool
	}{
		{StateInstalled, map[string]bool{"control start": true, "console command": true, "queue update": true, "queue delete": true}},
		{StateUpdateFailed, map[string]bool{"control start": true, "console command": true, "queue update": true, "queue delete": true}},
		{StateInstalling, map[string]bool{}},
		{StateUpdating, map[string]bool{}},
		{StateUninstalling, map[string]bool{}},
		{StateInstallFailed, map[string]bool{"queue delete": true}},
		{StateUninstallFailed, map[string]bool{"queue delete": true}},
	}
	for _, tt := range tests {
		for _, o := range ops {
			t.Run(tt.state+"/"+o.name, func(t *testing.T) {
				inst := e.instance(e.server, "minecraft-java", tt.state, mcPorts, true)
				before := e.agent.count()
				want, err := o.run(inst)
				if !tt.allowed[o.name] {
					if !errors.Is(err, ErrState) {
						t.Fatalf("err = %v, want ErrState", err)
					}
					if got := e.state(inst.ID); got != tt.state {
						t.Fatalf("state changed to %s on a refused operation", got)
					}
					if e.agent.count() != before {
						t.Fatal("a refused operation reached the agent")
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if want == "" {
					want = tt.state
				}
				if got := e.state(inst.ID); got != want {
					t.Fatalf("state = %s, want %s", got, want)
				}
			})
		}
	}

	t.Run("crashed transitional job no longer blocks a delete", func(t *testing.T) {
		inst := e.instance(e.server, "minecraft-java", StateInstalling, mcPorts, false)
		if _, _, err := e.svc.QueueDelete(e.ctx, inst.ID, inst.Name, true, by, nil); err != nil {
			t.Fatal(err)
		}
		if got := e.state(inst.ID); got != StateUninstalling {
			t.Fatalf("state = %s", got)
		}
	})
	t.Run("second delete while the first is queued", func(t *testing.T) {
		inst := e.instance(e.server, "minecraft-java", StateInstalled, mcPorts, true)
		if _, _, err := e.svc.QueueDelete(e.ctx, inst.ID, inst.Name, false, by, nil); err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.svc.QueueDelete(e.ctx, inst.ID, inst.Name, false, by, nil); !errors.Is(err, ErrState) {
			t.Fatalf("err = %v, want ErrState", err)
		}
	})
	t.Run("console on a template without a console", func(t *testing.T) {
		inst := e.instance(e.server, "valheim", StateInstalled, []Port{{Name: "game", Protocol: "udp", Port: 2456}}, true)
		if _, _, err := e.svc.ConsoleCommand(e.ctx, inst.ID, "list", call); !errors.Is(err, ErrState) {
			t.Fatalf("err = %v, want ErrState", err)
		}
	})
	t.Run("unknown control verb", func(t *testing.T) {
		inst := e.instance(e.server, "minecraft-java", StateInstalled, mcPorts, true)
		if _, err := e.svc.Control(e.ctx, inst.ID, "explode", call); !errors.Is(err, ErrInvalid) {
			t.Fatalf("err = %v, want ErrInvalid", err)
		}
	})
	t.Run("unknown instance", func(t *testing.T) {
		if _, _, err := e.svc.QueueDelete(e.ctx, uuid.New(), "x", false, by, nil); !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})
}

func TestIntegrationQueueDeleteConfirmName(t *testing.T) {
	e := newGuardEnv(t)
	by := Actor{Name: "alice"}
	tests := []struct {
		name    string
		confirm func(inst Instance) string
		wantErr error
	}{
		{"empty", func(Instance) string { return "" }, ErrInvalid},
		{"other name", func(Instance) string { return "someone-else" }, ErrInvalid},
		{"different case", func(i Instance) string { return strings.ToUpper(i.Name) }, ErrInvalid},
		{"trailing space", func(i Instance) string { return i.Name + " " }, ErrInvalid},
		{"exact name", func(i Instance) string { return i.Name }, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inst := e.instance(e.server, "minecraft-java", StateInstalled, []Port{{Name: "game", Protocol: "tcp", Port: 25565}}, true)
			auditCalls := 0
			audit := func(_ pgx.Tx, _ Instance, _ jobs.Record) error { auditCalls++; return nil }
			_, job, err := e.svc.QueueDelete(e.ctx, inst.ID, tt.confirm(inst), true, by, audit)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				if got := e.state(inst.ID); got != StateInstalled {
					t.Fatalf("state = %s after a refused delete", got)
				}
				if auditCalls != 0 {
					t.Fatal("audit written for a refused delete")
				}
				var n int
				if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM jobs WHERE target_id = $1 AND kind = $2`, inst.ID.String(), JobUninstall).Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n != 0 {
					t.Fatalf("%d uninstall jobs queued for a refused delete", n)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if job.Kind != JobUninstall || auditCalls != 1 {
				t.Fatalf("job %s, audit calls %d", job.Kind, auditCalls)
			}
		})
	}
}

// TestIntegrationQueueUpdateCheckDedupe: a second request while a check is
// queued returns the existing job and is still audited (existing=true).
func TestIntegrationQueueUpdateCheckDedupe(t *testing.T) {
	e := newGuardEnv(t)
	by := Actor{Name: "alice"}
	type call struct {
		job      uuid.UUID
		existing bool
	}
	var calls []call
	audit := func(_ pgx.Tx, j jobs.Record, existing bool) error {
		calls = append(calls, call{j.ID, existing})
		return nil
	}
	first, err := e.svc.QueueUpdateCheck(e.ctx, e.server, by, audit)
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.svc.QueueUpdateCheck(e.ctx, e.server, by, audit)
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID {
		t.Fatalf("second job %s, want existing %s", second.ID, first.ID)
	}
	want := []call{{first.ID, false}, {first.ID, true}}
	if !slices.Equal(calls, want) {
		t.Fatalf("audit calls %v, want %v", calls, want)
	}
	// Another scope (all servers) is a separate job.
	all, err := e.svc.QueueUpdateCheck(e.ctx, uuid.Nil, by, audit)
	if err != nil || all.ID == first.ID || calls[2].existing {
		t.Fatalf("all servers: %v %v %v", all.ID, err, calls)
	}
	// An audit error fails the request.
	boom := errors.New("audit down")
	if _, err := e.svc.QueueUpdateCheck(e.ctx, e.server, by, func(pgx.Tx, jobs.Record, bool) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want audit error", err)
	}
}

// TestIntegrationMapDBErrConstraints checks the constraint names mapDBErr
// relies on against the real schema.
func TestIntegrationMapDBErrConstraints(t *testing.T) {
	e := newGuardEnv(t)
	q := sqlc.New(e.pool)
	insert := func(server, user uuid.UUID, name string) error {
		_, err := q.InsertGameserverInstance(e.ctx, sqlc.InsertGameserverInstanceParams{
			ID: uuid.New(), ServerID: server, Name: name, TemplateID: "minecraft-java",
			Settings: []byte(`{}`), SecretKeys: []string{}, Ports: []byte(`[]`), CreatedBy: "test",
			CreatedByUserID: uuid.NullUUID{UUID: user, Valid: user != uuid.Nil},
		})
		return mapDBErr(err)
	}
	if err := insert(e.server, uuid.Nil, "dup"); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		err     error
		want    error
		message string
	}{
		{"duplicate name", insert(e.server, uuid.Nil, "dup"), ErrConflict, "name exists"},
		{"unknown server", insert(uuid.New(), uuid.Nil, "x1"), ErrNotFound, "server"},
		{"unknown user", insert(e.server, uuid.New(), "x2"), ErrNotFound, "acting user"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !errors.Is(tt.err, tt.want) || !strings.Contains(tt.err.Error(), tt.message) {
				t.Fatalf("err = %v, want %v (%q)", tt.err, tt.want, tt.message)
			}
		})
	}
}
