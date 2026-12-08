package gameservers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// ---------------------------------------------------------------------------
// GatewayAgent: error mapping of the transport
// ---------------------------------------------------------------------------

type fakeGateway struct {
	connected bool
	res       *agentv1.ActionResult
	err       error
	got       gateway.Request
}

func (g *fakeGateway) IsConnected(uuid.UUID) bool { return g.connected }

func (g *fakeGateway) Execute(_ context.Context, r gateway.Request) (*agentv1.ActionResult, error) {
	g.got = r
	return g.res, g.err
}

func TestGatewayAgentDo(t *testing.T) {
	ok := &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK}
	tests := []struct {
		name    string
		res     *agentv1.ActionResult
		err     error
		wantErr error
		wantMsg string
	}{
		{name: "ok", res: ok},
		{name: "not connected", err: gateway.ErrNotConnected, wantErr: ErrNotConnected},
		{name: "disconnected mid action", err: fmt.Errorf("wrap: %w", gateway.ErrDisconnected), wantErr: ErrNotConnected},
		{name: "rejected by the agent", err: fmt.Errorf("%w: bad signature", gateway.ErrRejected), wantErr: ErrRejected, wantMsg: "rejected by agent: bad signature"},
		{name: "other transport error", err: context.DeadlineExceeded, wantErr: context.DeadlineExceeded},
		{name: "error status with message", res: &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_ERROR, Error: "instance not found"},
			wantErr: ErrRejected, wantMsg: "rejected by agent: instance not found"},
		{name: "error status without message", res: &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_ERROR},
			wantErr: ErrRejected, wantMsg: "RESULT_STATUS_ERROR"},
		{name: "long agent error is truncated", res: &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_ERROR, Error: strings.Repeat("x", 5000)},
			wantErr: ErrRejected},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw := &fakeGateway{res: tt.res, err: tt.err}
			a := &GatewayAgent{GW: gw}
			sid := uuid.New()
			act := &agentv1.GameserverAction{Op: &agentv1.GameserverAction_Start{Start: &agentv1.GameserverStart{InstanceId: "mc1"}}}
			res, err := a.Do(context.Background(), Call{ServerID: sid, AuditID: "a1"}, act)
			if tt.wantErr == nil {
				if err != nil || res == nil {
					t.Fatalf("res %v err %v", res, err)
				}
			} else {
				if !errors.Is(err, tt.wantErr) || res != nil {
					t.Fatalf("err = %v (res %v), want %v", err, res, tt.wantErr)
				}
				if tt.wantMsg != "" && !strings.Contains(err.Error(), tt.wantMsg) {
					t.Fatalf("err = %q, want it to contain %q", err, tt.wantMsg)
				}
				if len(err.Error()) > 1100 {
					t.Fatalf("agent error not truncated (%d bytes)", len(err.Error()))
				}
			}
			// The request is addressed to the server, attributed to
			// "system" when no user is given and carries the action.
			if gw.got.AgentID != sid || gw.got.RequestedBy != "system" || gw.got.AuditID != "a1" {
				t.Fatalf("request %+v", gw.got)
			}
			env := &agentv1.ActionEnvelope{}
			gw.got.Set(env)
			if env.GetGameservers().GetStart().GetInstanceId() != "mc1" {
				t.Fatalf("envelope %v", env)
			}
		})
	}
	t.Run("requested by is kept", func(t *testing.T) {
		gw := &fakeGateway{res: ok, connected: true}
		a := &GatewayAgent{GW: gw}
		if _, err := a.Do(context.Background(), Call{RequestedBy: "alice"}, &agentv1.GameserverAction{}); err != nil {
			t.Fatal(err)
		}
		if gw.got.RequestedBy != "alice" || !a.IsConnected(uuid.New()) {
			t.Fatalf("request %+v", gw.got)
		}
	})
}

// ---------------------------------------------------------------------------
// Small helpers
// ---------------------------------------------------------------------------

func TestTruncate(t *testing.T) {
	tests := []struct {
		in   string
		n    int
		want string
	}{
		{"", 5, ""},
		{"short", 5, "short"},
		{"toolong", 4, "tool…"},
		{"ääää", 3, "ä…"}, // 3 bytes would split the second rune
		{"ä", 1, "…"},
	}
	for _, tt := range tests {
		got := truncate(tt.in, tt.n)
		if got != tt.want || !utf8.ValidString(got) {
			t.Errorf("truncate(%q, %d) = %q, want %q", tt.in, tt.n, got, tt.want)
		}
	}
}

func TestErrStale(t *testing.T) {
	err := fmt.Errorf("%w: changed meanwhile", ErrStale)
	if !errors.Is(err, ErrStale) || !errors.Is(err, ErrConflict) {
		t.Fatalf("ErrStale must match itself and ErrConflict: %v", err)
	}
	if errors.Is(fmt.Errorf("%w: port", ErrConflict), ErrStale) {
		t.Fatal("ErrConflict must not match ErrStale")
	}
	if ErrStale.Error() != ErrConflict.Error() {
		t.Fatalf("message %q", ErrStale.Error())
	}
}

func TestMapDBErr(t *testing.T) {
	other := errors.New("boom")
	tests := []struct {
		name string
		in   error
		want error
	}{
		{"no rows", pgx.ErrNoRows, ErrNotFound},
		{"wrapped no rows", fmt.Errorf("get: %w", pgx.ErrNoRows), ErrNotFound},
		{"unique name violation", &pgconn.PgError{Code: "23505", ConstraintName: constraintServerName}, ErrConflict},
		{"unknown unique violation", &pgconn.PgError{Code: "23505", ConstraintName: "gameserver_instances_pkey"}, nil},
		{"server foreign key violation", &pgconn.PgError{Code: "23503", ConstraintName: constraintServerFK}, ErrNotFound},
		{"user foreign key violation", &pgconn.PgError{Code: "23503", ConstraintName: constraintUserFK}, ErrNotFound},
		{"unknown foreign key violation", &pgconn.PgError{Code: "23503", ConstraintName: "other_fkey"}, nil},
		{"other pg error", &pgconn.PgError{Code: "40001"}, nil},
		{"other error", other, other},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mapDBErr(tt.in)
			if tt.want == nil {
				if !errors.Is(got, tt.in) {
					t.Fatalf("err = %v, want unchanged", got)
				}
				return
			}
			if !errors.Is(got, tt.want) {
				t.Fatalf("err = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestInvalidErr(t *testing.T) {
	other := errors.New("boom")
	if got := invalidErr(other); !errors.Is(got, other) || got.Error() != other.Error() {
		t.Fatalf("non-catalog error changed: %v", got)
	}
	s := catalogService(t)
	tpl, err := s.Template("minecraft-java")
	if err != nil {
		t.Fatal(err)
	}
	cerr := tpl.ValidateValues(map[string]string{"no_such_key": "1"})
	if cerr == nil {
		t.Fatal("expected a catalog validation error")
	}
	if got := invalidErr(cerr); !errors.Is(got, ErrInvalid) || !strings.Contains(got.Error(), "no_such_key") {
		t.Fatalf("err = %v", got)
	}
}

func TestOperable(t *testing.T) {
	want := map[string]bool{
		StateInstalled: true, StateUpdateFailed: true,
		StateInstalling: false, StateInstallFailed: false, StateUpdating: false, StateUninstalling: false, StateUninstallFailed: false, "": false,
	}
	for st, ok := range want {
		var i Instance
		i.State = st
		if i.Operable() != ok {
			t.Errorf("Operable(%q) = %v, want %v", st, !ok, ok)
		}
	}
}

func TestDecodeInstance(t *testing.T) {
	id := uuid.New()
	tests := []struct {
		name     string
		settings string
		ports    string
		wantErr  string
		wantPort []Port
	}{
		{name: "empty columns", wantPort: nil},
		{name: "values", settings: `{"motd":"hi"}`, ports: `[{"name":"game","protocol":"tcp","port":25565}]`,
			wantPort: []Port{{Name: "game", Protocol: "tcp", Port: 25565}}},
		{name: "broken settings", settings: `[`, wantErr: "settings"},
		{name: "broken ports", settings: `{}`, ports: `{"x":1}`, wantErr: "ports"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := sqlc.GameserverInstance{ID: id}
			if tt.settings != "" {
				r.Settings = []byte(tt.settings)
			}
			if tt.ports != "" {
				r.Ports = []byte(tt.ports)
			}
			inst, err := decodeInstance(r)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || !strings.Contains(err.Error(), id.String()) {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if inst.SettingsMap == nil {
				t.Fatal("settings map must never be nil")
			}
			if fmt.Sprint(inst.PortList) != fmt.Sprint(tt.wantPort) {
				t.Fatalf("ports %v", inst.PortList)
			}
		})
	}
	if _, err := decodeInstances([]sqlc.GameserverInstance{{ID: id, Settings: []byte("x")}}); err == nil {
		t.Fatal("decodeInstances ignored a broken row")
	}
}

func TestJSONColumnsNeverNull(t *testing.T) {
	if got := string(portsJSON(nil)); got != "[]" {
		t.Fatalf("portsJSON(nil) = %s", got)
	}
	if got := string(settingsJSON(nil)); got != "{}" {
		t.Fatalf("settingsJSON(nil) = %s", got)
	}
}

func TestPlayersOf(t *testing.T) {
	on, mx := playersOf(&agentv1.GameserverInstance{PlayersOnline: 3, PlayersMax: 10})
	if on.Valid || mx.Valid {
		t.Fatal("players reported without players_known")
	}
	on, mx = playersOf(&agentv1.GameserverInstance{PlayersKnown: true, PlayersOnline: 3, PlayersMax: 10})
	if !on.Valid || on.Int32 != 3 || !mx.Valid || mx.Int32 != 10 {
		t.Fatalf("players %v %v", on, mx)
	}
	// Absurd agent values must not overflow int32.
	on, mx = playersOf(&agentv1.GameserverInstance{PlayersKnown: true, PlayersOnline: 1 << 31, PlayersMax: ^uint32(0)})
	if on.Int32 != 1<<30 || mx.Int32 != 1<<30 {
		t.Fatalf("players not clamped: %v %v", on, mx)
	}
}

func TestPortsFromAgent(t *testing.T) {
	got := portsFromAgent([]*agentv1.GameserverPort{{Name: "game", Protocol: "udp", Port: 2456}})
	if len(got) != 1 || got[0] != (Port{Name: "game", Protocol: "udp", Port: 2456}) {
		t.Fatalf("ports %v", got)
	}
	if got := portsFromAgent(nil); got == nil || len(got) != 0 {
		t.Fatalf("nil ports = %#v", got)
	}
}

// ---------------------------------------------------------------------------
// Service construction and validation before any database access
// ---------------------------------------------------------------------------

type nopDB struct{ sqlc.DBTX }

func (nopDB) Begin(context.Context) (pgx.Tx, error) { return nil, errors.New("no database") }

type nopJobs struct{}

func (nopJobs) Enqueue(context.Context, sqlc.DBTX, string, any, jobs.EnqueueOptions) (jobs.Record, error) {
	return jobs.Record{}, errors.New("no jobs")
}

func (nopJobs) Get(context.Context, uuid.UUID) (jobs.Record, error) {
	return jobs.Record{}, jobs.ErrNotFound
}

func testSealer(t *testing.T) *crypto.Sealer {
	t.Helper()
	kek, err := crypto.NewKEK(bytes.Repeat([]byte{5}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return crypto.NewSealer(kek)
}

func TestNewRequiresDependencies(t *testing.T) {
	sealer := testSealer(t)
	full := Options{DB: nopDB{}, Agent: &recordingAgent{}, Jobs: nopJobs{}, JobGet: nopJobs{}, Sealer: sealer, Config: DefaultConfig()}
	tests := []struct {
		name   string
		mutate func(*Options)
		want   string
	}{
		{"complete", func(*Options) {}, ""},
		{"zero config gets defaults", func(o *Options) { o.Config = Config{} }, ""},
		{"no db", func(o *Options) { o.DB = nil }, "required"},
		{"no agent", func(o *Options) { o.Agent = nil }, "required"},
		{"no jobs", func(o *Options) { o.Jobs = nil }, "required"},
		{"no job getter", func(o *Options) { o.JobGet = nil }, "required"},
		{"no sealer", func(o *Options) { o.Sealer = nil }, "required"},
		{"invalid config", func(o *Options) { o.Config.Console.MinRole = "readonly" }, "min_role"},
		// A configured but absent template_dir adds no templates.
		{"absent template dir", func(o *Options) { o.Config.TemplateDir = "/nonexistent/zenitdeck-templates" }, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := full
			tt.mutate(&o)
			s, err := New(o)
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				if s.Catalog() == nil || s.Config().ActionTimeout.Duration == 0 {
					t.Fatalf("service not initialized: %+v", s.Config())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

// Input validation happens before the database or the agent is touched.
func TestValidationBeforeDatabase(t *testing.T) {
	agent := &recordingAgent{}
	s, err := New(Options{DB: nopDB{}, Agent: agent, Jobs: nopJobs{}, JobGet: nopJobs{}, Sealer: testSealer(t), Config: DefaultConfig()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	id := uuid.New()
	tests := []struct {
		name string
		run  func() error
	}{
		{"console command with a newline", func() error {
			_, _, err := s.ConsoleCommand(ctx, id, "say a\nstop", Call{})
			return err
		}},
		{"empty console command", func() error {
			_, _, err := s.ConsoleCommand(ctx, id, "", Call{})
			return err
		}},
		{"console command too long", func() error {
			_, _, err := s.ConsoleCommand(ctx, id, strings.Repeat("a", s.Config().Console.MaxCommandBytes+1), Call{})
			return err
		}},
		{"update with an invalid version", func() error {
			_, _, err := s.QueueUpdate(ctx, id, "1.21; rm -rf /", false, Actor{}, nil)
			return err
		}},
		{"settings update without changes", func() error {
			_, err := s.UpdateSettings(ctx, UpdateInput{ID: id}, Call{}, nil)
			return err
		}},
		{"create with an invalid name", func() error {
			_, _, err := s.Create(ctx, CreateInput{ServerID: uuid.New(), Name: "../etc", TemplateID: "minecraft-java", Settings: map[string]string{"eula": "true"}}, Actor{}, nil)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.run(); !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
			if agent.count() != 0 {
				t.Fatal("invalid input reached the agent")
			}
		})
	}
	if _, err := s.Template("doom"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown template: %v", err)
	}
}

// The sealed secrets of an install job are bound to that job.
func TestInstallAADBindsJob(t *testing.T) {
	sealer := testSealer(t)
	j1, j2 := uuid.New(), uuid.New()
	ct, err := sealer.Seal([]byte(`{"rcon_password":"hunter2hunter2"}`), installAAD(j1))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ct, []byte("hunter2")) {
		t.Fatal("plaintext in the sealed payload")
	}
	if _, err := sealer.Open(ct, installAAD(j2)); err == nil {
		t.Fatal("sealed settings opened with another job's AAD")
	}
	if pt, err := sealer.Open(ct, installAAD(j1)); err != nil || !bytes.Contains(pt, []byte("hunter2")) {
		t.Fatalf("open: %v", err)
	}
}

// ---------------------------------------------------------------------------
// jobFinished and RegisterJobs
// ---------------------------------------------------------------------------

type fakeJobGet struct {
	rec jobs.Record
	err error
}

func (f fakeJobGet) Get(context.Context, uuid.UUID) (jobs.Record, error) { return f.rec, f.err }

func TestJobFinished(t *testing.T) {
	withJob := Instance{}
	withJob.JobID = uuid.NullUUID{UUID: uuid.New(), Valid: true}
	tests := []struct {
		name string
		inst Instance
		get  fakeJobGet
		want bool
	}{
		{"no job", Instance{}, fakeJobGet{}, true},
		{"job vanished", withJob, fakeJobGet{err: fmt.Errorf("x: %w", jobs.ErrNotFound)}, true},
		{"lookup failed", withJob, fakeJobGet{err: errors.New("db down")}, false},
		{"queued", withJob, fakeJobGet{rec: jobs.Record{State: string(jobs.StateQueued)}}, false},
		{"running", withJob, fakeJobGet{rec: jobs.Record{State: string(jobs.StateRunning)}}, false},
		{"succeeded", withJob, fakeJobGet{rec: jobs.Record{State: string(jobs.StateSucceeded)}}, true},
		{"failed", withJob, fakeJobGet{rec: jobs.Record{State: string(jobs.StateFailed)}}, true},
		{"canceled", withJob, fakeJobGet{rec: jobs.Record{State: string(jobs.StateCanceled)}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Service{o: Options{JobGet: tt.get}}
			if got := s.jobFinished(context.Background(), tt.inst); got != tt.want {
				t.Fatalf("jobFinished = %v, want %v", got, tt.want)
			}
		})
	}
}

type fakeRegistrar struct {
	kinds map[string]jobs.KindOptions
	fail  string
}

func (r *fakeRegistrar) Register(kind string, _ jobs.HandlerFunc, o jobs.KindOptions) error {
	if kind == r.fail {
		return errors.New("duplicate kind")
	}
	if r.kinds == nil {
		r.kinds = map[string]jobs.KindOptions{}
	}
	r.kinds[kind] = o
	return nil
}

func TestRegisterJobs(t *testing.T) {
	s := catalogService(t)
	reg := &fakeRegistrar{}
	if err := s.RegisterJobs(reg); err != nil {
		t.Fatal(err)
	}
	wantTimeout := s.cfg.InstallTimeout.Duration + s.cfg.ActionTimeout.Duration
	for _, k := range []string{JobInstall, JobUpdate, JobUninstall} {
		o, ok := reg.kinds[k]
		// Not repeatable: one attempt, fail on lease expiry.
		if !ok || o.MaxAttempts != 1 || o.OnLeaseExpiry != jobs.LeaseFail || o.Timeout != wantTimeout {
			t.Errorf("%s: %+v (registered %v)", k, o, ok)
		}
	}
	if o := reg.kinds[JobUpdateCheck]; o.OnLeaseExpiry != jobs.LeaseRequeue || o.Timeout != s.cfg.UpdateCheck.Timeout.Duration {
		t.Errorf("update check: %+v", o)
	}
	for _, k := range []string{JobInstall, JobUpdateCheck} {
		if err := s.RegisterJobs(&fakeRegistrar{fail: k}); err == nil {
			t.Errorf("registration error of %s ignored", k)
		}
	}
}

func TestRunSchedulerDisabled(t *testing.T) {
	s := catalogService(t)
	s.cfg.UpdateCheck.Disabled = true
	done := make(chan struct{})
	go func() {
		s.RunScheduler(context.Background()) // must return at once
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunScheduler did not return although the update check is disabled")
	}
}
