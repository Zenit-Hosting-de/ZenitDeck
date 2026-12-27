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
		{"a\x00b\x00c", 5, "abc"},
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

func TestPublicAndPortsStripNUL(t *testing.T) {
	s := catalogService(t)
	tpl, err := s.Template("minecraft-java")
	if err != nil {
		t.Fatal(err)
	}
	pub, keys := publicFromAgent(tpl, &agentv1.GameserverInstance{
		Settings:   map[string]string{"motd": "hi\x00there"},
		SecretKeys: []string{"rcon_password"},
	})
	if pub["motd"] != "hithere" || len(keys) != 1 || keys[0] != "rcon_password" {
		t.Fatalf("pub=%v keys=%v", pub, keys)
	}
	ports := portsFromAgent([]*agentv1.GameserverPort{{Name: "ga\x00me", Protocol: "tc\x00p", Port: 25565}})
	if ports[0].Name != "game" || ports[0].Protocol != "tcp" {
		t.Fatalf("ports=%+v", ports)
	}
}

// fakeRow / fakeRows / fakeTx / fakeDB simulate the exact SQL calls made by
// UpdateSettings so we can assert no transaction or advisory lock is held
// during the synchronous agent RPC even without Docker.
type fakeRow struct {
	scanFn func(dest ...any) error
}

func (r fakeRow) Scan(dest ...any) error { return r.scanFn(dest...) }

type fakeRows struct {
	pgx.Rows
	idx  int
	rows [][]any
	err  error
}

func (r *fakeRows) Close()                                       {}
func (r *fakeRows) Err() error                                   { return r.err }
func (r *fakeRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *fakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeRows) Next() bool                                   { r.idx++; return r.idx <= len(r.rows) }
func (r *fakeRows) Values() ([]any, error)                       { return r.rows[r.idx-1], nil }
func (r *fakeRows) RawValues() [][]byte                          { return nil }
func (r *fakeRows) Conn() *pgx.Conn                              { return nil }
func (r *fakeRows) Scan(dest ...any) error {
	row := r.rows[r.idx-1]
	for i := range dest {
		switch d := dest[i].(type) {
		case *uuid.UUID:
			*d = row[i].(uuid.UUID)
		case *string:
			*d = row[i].(string)
		case *[]byte:
			*d = row[i].([]byte)
		default:
			return fmt.Errorf("unexpected scan dest %T", dest[i])
		}
	}
	return nil
}

type fakeUpdateDB struct {
	activeTx     int
	lockCalls    int
	serverLocked bool
	txCount      int
	commitCount  int
	rollbackCnt  int
	updateCalls  int
	row          sqlc.GameserverInstance
	onUpdate     func()
}

func (d *fakeUpdateDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "pg_advisory_xact_lock") {
		d.lockCalls++
		d.serverLocked = true
	}
	return pgconn.CommandTag{}, nil
}

func (d *fakeUpdateDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "SELECT id, name, ports FROM gameserver_instances") {
		return &fakeRows{rows: [][]any{{d.row.ID, d.row.Name, d.row.Ports}}}, nil
	}
	return &fakeRows{}, nil
}

func (d *fakeUpdateDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return fakeRow{scanFn: func(dest ...any) error {
		switch {
		case strings.Contains(sql, "UPDATE gameserver_instances\nSET settings"):
			d.updateCalls++
			d.row.Version++
			d.row.Settings = args[0].([]byte)
			d.row.SecretKeys = args[1].([]string)
			d.row.Ports = args[2].([]byte)
			if d.onUpdate != nil {
				d.onUpdate()
			}
		case strings.Contains(sql, "UPDATE gameserver_instances\nSET status"):
			d.row.Status = args[0].(string)
		case strings.Contains(sql, "RETURNING"):
			return errors.New("not implemented")
		}
		// Scan all 24 columns of sqlc.GameserverInstance.
		r := d.row
		*(dest[0].(*uuid.UUID)) = r.ID
		*(dest[1].(*uuid.UUID)) = r.ServerID
		*(dest[2].(*string)) = r.Name
		*(dest[3].(*string)) = r.TemplateID
		*(dest[4].(*string)) = r.GameVersion
		*(dest[5].(*[]byte)) = r.Settings
		*(dest[6].(*[]string)) = r.SecretKeys
		*(dest[7].(*[]byte)) = r.Ports
		*(dest[8].(*string)) = r.State
		*(dest[9].(*string)) = r.Status
		*(dest[13].(*string)) = r.InstalledBuild
		*(dest[14].(*string)) = r.LatestBuild
		*(dest[15].(*bool)) = r.UpdateAvailable
		*(dest[18].(*string)) = r.Error
		*(dest[19].(*int32)) = r.Version
		*(dest[20].(*string)) = r.CreatedBy
		return nil
	}}
}

func (d *fakeUpdateDB) Begin(ctx context.Context) (pgx.Tx, error) {
	d.activeTx++
	d.txCount++
	return &fakeUpdateTx{db: d, snap: d.row}, nil
}

type fakeUpdateTx struct {
	db     *fakeUpdateDB
	snap   sqlc.GameserverInstance
	closed bool
}

func (t *fakeUpdateTx) Begin(context.Context) (pgx.Tx, error) { return nil, errors.New("nested tx") }
func (t *fakeUpdateTx) Commit(context.Context) error {
	if t.closed {
		return pgx.ErrTxClosed
	}
	t.closed = true
	t.db.activeTx--
	t.db.serverLocked = false
	t.db.commitCount++
	return nil
}
func (t *fakeUpdateTx) Rollback(context.Context) error {
	if t.closed {
		return nil
	}
	t.closed = true
	t.db.row = t.snap
	t.db.activeTx--
	t.db.serverLocked = false
	t.db.rollbackCnt++
	return nil
}
func (t *fakeUpdateTx) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	return 0, nil
}
func (t *fakeUpdateTx) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults { return nil }
func (t *fakeUpdateTx) LargeObjects() pgx.LargeObjects                         { return pgx.LargeObjects{} }
func (t *fakeUpdateTx) Prepare(context.Context, string, string) (*pgconn.StatementDescription, error) {
	return nil, nil
}
func (t *fakeUpdateTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return t.db.Exec(ctx, sql, args...)
}
func (t *fakeUpdateTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return t.db.Query(ctx, sql, args...)
}
func (t *fakeUpdateTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return t.db.QueryRow(ctx, sql, args...)
}
func (t *fakeUpdateTx) Conn() *pgx.Conn { return nil }

type callbackAgent struct {
	do func(ctx context.Context, c Call, a *agentv1.GameserverAction) (*agentv1.ActionResult, error)
}

func (a callbackAgent) IsConnected(uuid.UUID) bool { return true }
func (a callbackAgent) Do(ctx context.Context, c Call, act *agentv1.GameserverAction) (*agentv1.ActionResult, error) {
	return a.do(ctx, c, act)
}

func TestUpdateSettingsNoDBLockAcrossAgentRPC(t *testing.T) {
	newRow := func() sqlc.GameserverInstance {
		return sqlc.GameserverInstance{
			ID: uuid.New(), ServerID: uuid.New(), Name: "mc1", TemplateID: "minecraft-java",
			Settings: []byte(`{"eula":"true","port":"25565","rcon_port":"25575"}`), SecretKeys: []string{},
			Ports: []byte(`[{"name":"game","protocol":"tcp","port":25565},{"name":"rcon","protocol":"tcp","port":25575}]`),
			State: StateInstalled, Status: StatusStopped, Version: 1,
		}
	}
	okResp := func() (*agentv1.ActionResult, error) {
		return &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK,
			Result: &agentv1.ActionResult_GameserverInstance{GameserverInstance: &agentv1.GameserverInstance{
				State: agentv1.GameserverRunState_GAMESERVER_RUN_STATE_RUNNING, Settings: map[string]string{"motd": "new\x00motd"},
				Ports: []*agentv1.GameserverPort{{Name: "game", Protocol: "tcp", Port: 25565}},
			}}}, nil
	}

	t.Run("releases tx and advisory lock before RPC", func(t *testing.T) {
		db := &fakeUpdateDB{row: newRow()}
		s := catalogService(t)
		s.o.DB = db
		s.q = sqlc.New(db)
		var sawActiveTx int
		var sawLocked bool
		s.o.Agent = callbackAgent{do: func(context.Context, Call, *agentv1.GameserverAction) (*agentv1.ActionResult, error) {
			sawActiveTx = db.activeTx
			sawLocked = db.serverLocked
			return okResp()
		}}
		out, err := s.UpdateSettings(context.Background(), UpdateInput{ID: db.row.ID, ExpectedVersion: 1, Settings: map[string]string{"motd": "hello"}}, Call{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if sawActiveTx != 0 || sawLocked {
			t.Fatalf("held DB state across agent RPC: activeTx=%d serverLocked=%v", sawActiveTx, sawLocked)
		}
		if db.txCount != 2 || db.commitCount != 2 || db.lockCalls != 2 || out.Version != 2 || out.SettingsMap["motd"] != "newmotd" {
			t.Fatalf("unexpected tx/lock/out: tx=%d commit=%d locks=%d out=%+v", db.txCount, db.commitCount, db.lockCalls, out)
		}
		s.lockMu.Lock()
		leaked := len(s.instLocks)
		s.lockMu.Unlock()
		if leaked != 0 {
			t.Fatalf("instLocks leaked %d entries", leaked)
		}
	})

	t.Run("detects concurrent version change in commit tx", func(t *testing.T) {
		db := &fakeUpdateDB{row: newRow()}
		s := catalogService(t)
		s.o.DB = db
		s.q = sqlc.New(db)
		s.o.Agent = callbackAgent{do: func(context.Context, Call, *agentv1.GameserverAction) (*agentv1.ActionResult, error) {
			db.row.Version = 2
			return okResp()
		}}
		_, err := s.UpdateSettings(context.Background(), UpdateInput{ID: db.row.ID, ExpectedVersion: 1, Settings: map[string]string{"motd": "hello"}}, Call{}, nil)
		if !errors.Is(err, ErrStale) || db.updateCalls != 0 {
			t.Fatalf("err=%v updates=%d, want ErrStale with 0 updates", err, db.updateCalls)
		}
	})

	t.Run("audit error rolls back commit tx", func(t *testing.T) {
		db := &fakeUpdateDB{row: newRow()}
		s := catalogService(t)
		s.o.DB = db
		s.q = sqlc.New(db)
		s.o.Agent = callbackAgent{do: func(context.Context, Call, *agentv1.GameserverAction) (*agentv1.ActionResult, error) {
			return okResp()
		}}
		boom := errors.New("audit down")
		_, err := s.UpdateSettings(context.Background(), UpdateInput{ID: db.row.ID, Settings: map[string]string{"motd": "hello"}}, Call{},
			func(pgx.Tx, Instance) error { return boom })
		if !errors.Is(err, boom) || db.row.Version != 1 || db.rollbackCnt != 1 {
			t.Fatalf("err=%v version=%d rollbacks=%d", err, db.row.Version, db.rollbackCnt)
		}
	})

	t.Run("lockInstance cancels cleanly without leak", func(t *testing.T) {
		s := catalogService(t)
		id := uuid.New()
		unlock, err := s.lockInstance(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := s.lockInstance(ctx, id); !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v, want Canceled", err)
		}
		unlock()
		s.lockMu.Lock()
		leaked := len(s.instLocks)
		s.lockMu.Unlock()
		if leaked != 0 {
			t.Fatalf("instLocks leaked %d entries", leaked)
		}
	})
}
