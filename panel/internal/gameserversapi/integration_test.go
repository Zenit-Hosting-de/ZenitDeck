package gameserversapi

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gameservers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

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

// fakeAgent simulates the node agent's gameserver handler.
type fakeAgent struct {
	mu        sync.Mutex
	installs  []*agentv1.GameserverInstall
	actions   []string
	running   bool
	motd      string
	build     string
	latest    string
	uninstall []string
}

func (f *fakeAgent) IsConnected(uuid.UUID) bool { return true }

func (f *fakeAgent) instance(id string) *agentv1.GameserverInstance {
	st := agentv1.GameserverRunState_GAMESERVER_RUN_STATE_STOPPED
	if f.running {
		st = agentv1.GameserverRunState_GAMESERVER_RUN_STATE_RUNNING
	}
	return &agentv1.GameserverInstance{
		InstanceId: id, TemplateId: "minecraft-java", State: st, InstalledBuild: f.build,
		// The agent reports settings; a (buggy) secret value must be dropped by the panel.
		Settings:     map[string]string{"motd": f.motd, "port": "25565", "rcon_port": "25575", "eula": "true", "rcon_password": "hunter2hunter2"},
		SecretKeys:   []string{"rcon_password"},
		Ports:        []*agentv1.GameserverPort{{Name: "game", Protocol: "tcp", Port: 25565}, {Name: "rcon", Protocol: "tcp", Port: 25575}},
		PlayersKnown: f.running, PlayersOnline: 1, PlayersMax: 20,
	}
}

func (f *fakeAgent) Do(_ context.Context, c gameservers.Call, a *agentv1.GameserverAction) (*agentv1.ActionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK}
	op := func(id string) {
		r.Result = &agentv1.ActionResult_GameserverOperation{GameserverOperation: &agentv1.GameserverOperationResult{Instance: f.instance(id), Output: "done"}}
	}
	inst := func(id string) {
		r.Result = &agentv1.ActionResult_GameserverInstance{GameserverInstance: f.instance(id)}
	}
	switch x := a.GetOp().(type) {
	case *agentv1.GameserverAction_Install:
		f.installs = append(f.installs, x.Install)
		f.motd, f.build, f.running = x.Install.GetSettings()["motd"], "1.21.3", x.Install.GetStart()
		op(x.Install.GetInstanceId())
	case *agentv1.GameserverAction_Update:
		f.build = f.latest
		op(x.Update.GetInstanceId())
	case *agentv1.GameserverAction_Uninstall:
		f.uninstall = append(f.uninstall, x.Uninstall.GetInstanceId())
		op(x.Uninstall.GetInstanceId())
	case *agentv1.GameserverAction_Start:
		f.running = true
		inst(x.Start.GetInstanceId())
	case *agentv1.GameserverAction_Stop:
		f.running = false
		inst(x.Stop.GetInstanceId())
	case *agentv1.GameserverAction_Restart:
		f.running = true
		inst(x.Restart.GetInstanceId())
	case *agentv1.GameserverAction_Status:
		inst(x.Status.GetInstanceId())
	case *agentv1.GameserverAction_Configure:
		if v, ok := x.Configure.GetSet()["motd"]; ok {
			f.motd = v
		}
		inst(x.Configure.GetInstanceId())
	case *agentv1.GameserverAction_ConsoleCommand:
		r.Result = &agentv1.ActionResult_GameserverConsole{GameserverConsole: &agentv1.GameserverConsoleResult{
			Output: "There are 1 of a max of 20 players online: steve"}}
	case *agentv1.GameserverAction_BuildInfo:
		r.Result = &agentv1.ActionResult_GameserverBuildInfo{GameserverBuildInfo: &agentv1.GameserverBuildInfo{
			InstanceId: x.BuildInfo.GetInstanceId(), InstalledBuild: f.build, LatestBuild: f.latest, UpdateAvailable: f.build != f.latest, Source: "minecraft"}}
	}
	f.actions = append(f.actions, c.RequestedBy+":"+strings.TrimPrefix(strings.SplitN(a.String(), ":", 2)[0], " "))
	return r, nil
}

func TestIntegrationGameservers(t *testing.T) {
	pool := startDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := quietLog()

	server := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO servers (id, name, status) VALUES ($1, 'game-1', 'online')`, server); err != nil {
		t.Fatal(err)
	}
	userID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, username, password_hash, role) VALUES ($1, 'alice', 'x', 'operator')`, userID); err != nil {
		t.Fatal(err)
	}
	kek, err := crypto.NewKEK(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	jcfg := jobs.DefaultConfig()
	jcfg.PollInterval = jobs.Duration{Duration: 100 * time.Millisecond}
	engine, err := jobs.New(pool, jcfg, log)
	if err != nil {
		t.Fatal(err)
	}
	agent := &fakeAgent{latest: "1.21.4"}
	cfg := gameservers.DefaultConfig()
	cfg.MaxInstancesPerServer = 3
	svc, err := gameservers.New(gameservers.Options{DB: pool, Agent: agent, Jobs: engine, JobGet: engine, Sealer: crypto.NewSealer(kek), Config: cfg, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterJobs(engine); err != nil {
		t.Fatal(err)
	}
	go func() { _ = engine.Run(ctx) }()
	api, err := New(Options{Service: svc, Servers: sqlc.New(pool), Audit: audit.New(pool, log), Tickets: NewTicketStore(svc.Config().Console),
		SessionToken: func(context.Context) string { return "session-token" }, FreshMFAWindow: 5 * time.Minute, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	op := auth.WithPrincipal(ctx, auth.Principal{UserID: userID, Username: "alice", Role: auth.RoleOperator, MFA: true, MFAAt: time.Now()})

	waitJob := func(id string, want jobs.State) jobs.Record {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			rec, err := engine.Get(ctx, uuid.MustParse(id))
			if err != nil {
				t.Fatal(err)
			}
			if jobs.State(rec.State).Final() {
				if rec.State != string(want) {
					t.Fatalf("job %s: %s %s", rec.Kind, rec.State, rec.Error)
				}
				return rec
			}
			if time.Now().After(deadline) {
				t.Fatalf("job %s still %s", rec.Kind, rec.State)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	get := func(id string) *apiv1.GameserverInstance {
		t.Helper()
		r, err := api.GetInstance(op, connect.NewRequest(&apiv1.GetGameserverInstanceRequest{Id: id}))
		if err != nil {
			t.Fatal(err)
		}
		return r.Msg.GetInstance()
	}

	// Templates.
	tl, err := api.ListTemplates(op, connect.NewRequest(&apiv1.ListGameserverTemplatesRequest{}))
	if err != nil || len(tl.Msg.GetTemplates()) < 4 {
		t.Fatalf("templates %v %v", tl, err)
	}

	// Create validation (table-driven).
	createTests := []struct {
		name string
		req  *apiv1.CreateGameserverInstanceRequest
		code connect.Code
	}{
		{"bad name", &apiv1.CreateGameserverInstanceRequest{ServerId: server.String(), Name: "Bad Name", TemplateId: "minecraft-java", Settings: map[string]string{"eula": "true"}}, connect.CodeInvalidArgument},
		{"unknown template", &apiv1.CreateGameserverInstanceRequest{ServerId: server.String(), Name: "x1", TemplateId: "doom"}, connect.CodeNotFound},
		{"eula missing", &apiv1.CreateGameserverInstanceRequest{ServerId: server.String(), Name: "x1", TemplateId: "minecraft-java"}, connect.CodeInvalidArgument},
		{"injection", &apiv1.CreateGameserverInstanceRequest{ServerId: server.String(), Name: "x1", TemplateId: "minecraft-java", Settings: map[string]string{"eula": "true", "motd": "a\nenable-query=true"}}, connect.CodeInvalidArgument},
		{"unknown server", &apiv1.CreateGameserverInstanceRequest{ServerId: uuid.NewString(), Name: "x1", TemplateId: "minecraft-java", Settings: map[string]string{"eula": "true"}}, connect.CodeNotFound},
	}
	for _, tc := range createTests {
		if _, err := api.CreateInstance(op, connect.NewRequest(tc.req)); connect.CodeOf(err) != tc.code {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}

	// Create + install job; the secret is sealed.
	cr, err := api.CreateInstance(op, connect.NewRequest(&apiv1.CreateGameserverInstanceRequest{
		ServerId: server.String(), Name: "mc1", TemplateId: "minecraft-java", GameVersion: "1.21.3", Start: true,
		Settings: map[string]string{"eula": "true", "motd": "Hello", "rcon_password": "hunter2hunter2"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	id := cr.Msg.GetInstance().GetId()
	if cr.Msg.GetInstance().GetState() != apiv1.GameserverInstanceState_GAMESERVER_INSTANCE_STATE_INSTALLING || cr.Msg.GetJobId() == "" {
		t.Fatalf("created %v", cr.Msg)
	}
	var payload string
	if err := pool.QueryRow(ctx, `SELECT payload::text FROM jobs WHERE id = $1`, cr.Msg.GetJobId()).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(payload, "hunter2") {
		t.Fatal("secret in job payload")
	}
	waitJob(cr.Msg.GetJobId(), jobs.StateSucceeded)
	if len(agent.installs) != 1 || agent.installs[0].GetSettings()["rcon_password"] != "hunter2hunter2" || agent.installs[0].GetInstanceId() != "mc1" {
		t.Fatalf("install %v", agent.installs)
	}
	inst := get(id)
	if inst.GetState() != apiv1.GameserverInstanceState_GAMESERVER_INSTANCE_STATE_INSTALLED || inst.GetStatus() != apiv1.GameserverRunStatus_GAMESERVER_RUN_STATUS_RUNNING ||
		inst.GetInstalledBuild() != "1.21.3" || inst.GetSettings()["rcon_password"] != "" || inst.GetSecretKeys()[0] != "rcon_password" ||
		inst.GetServerName() != "game-1" || inst.GetTemplateName() == "" || !inst.GetPlayersKnown() {
		t.Fatalf("installed %v", inst)
	}
	var settings string
	if err := pool.QueryRow(ctx, `SELECT settings::text FROM gameserver_instances WHERE id = $1`, id).Scan(&settings); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(settings, "hunter2") {
		t.Fatal("secret stored in the panel database")
	}

	// Conflicts: name and ports.
	conflictTests := []struct {
		name     string
		settings map[string]string
		inst     string
	}{
		{"same name", map[string]string{"eula": "true", "port": "25600", "rcon_port": "25601"}, "mc1"},
		{"same ports", map[string]string{"eula": "true"}, "mc2"},
	}
	for _, tc := range conflictTests {
		_, err := api.CreateInstance(op, connect.NewRequest(&apiv1.CreateGameserverInstanceRequest{ServerId: server.String(), Name: tc.inst, TemplateId: "minecraft-java", Settings: tc.settings}))
		if connect.CodeOf(err) != connect.CodeAlreadyExists {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}

	// Lifecycle.
	for _, tc := range []struct {
		call func() (*connect.Response[apiv1.GameserverInstanceActionResponse], error)
		want apiv1.GameserverRunStatus
	}{
		{func() (*connect.Response[apiv1.GameserverInstanceActionResponse], error) {
			return api.StopInstance(op, connect.NewRequest(&apiv1.GameserverInstanceActionRequest{Id: id}))
		}, apiv1.GameserverRunStatus_GAMESERVER_RUN_STATUS_STOPPED},
		{func() (*connect.Response[apiv1.GameserverInstanceActionResponse], error) {
			return api.StartInstance(op, connect.NewRequest(&apiv1.GameserverInstanceActionRequest{Id: id}))
		}, apiv1.GameserverRunStatus_GAMESERVER_RUN_STATUS_RUNNING},
		{func() (*connect.Response[apiv1.GameserverInstanceActionResponse], error) {
			return api.RestartInstance(op, connect.NewRequest(&apiv1.GameserverInstanceActionRequest{Id: id}))
		}, apiv1.GameserverRunStatus_GAMESERVER_RUN_STATUS_RUNNING},
	} {
		r, err := tc.call()
		if err != nil || r.Msg.GetInstance().GetStatus() != tc.want {
			t.Fatalf("control %v %v", r, err)
		}
	}

	// Settings with optimistic locking.
	if _, err := api.UpdateInstance(op, connect.NewRequest(&apiv1.UpdateGameserverInstanceRequest{Id: id, ExpectedVersion: 99, Settings: map[string]string{"motd": "x"}})); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("stale version: %v", err)
	}
	if _, err := api.UpdateInstance(op, connect.NewRequest(&apiv1.UpdateGameserverInstanceRequest{Id: id, Settings: map[string]string{"level_name": "other"}})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("immutable: %v", err)
	}
	ur, err := api.UpdateInstance(op, connect.NewRequest(&apiv1.UpdateGameserverInstanceRequest{Id: id, ExpectedVersion: get(id).GetVersion(), Settings: map[string]string{"motd": "Welcome"}}))
	if err != nil || ur.Msg.GetInstance().GetSettings()["motd"] != "Welcome" {
		t.Fatalf("update %v %v", ur, err)
	}

	// A job that ended without its handler finishing the operation (panel
	// restart during the job, canceled job) leaves no instance stuck in a
	// transitional state: the instance becomes update_failed and operable.
	if _, err := pool.Exec(ctx, `UPDATE gameserver_instances SET state = 'updating', job_id = $2 WHERE id = $1`, id, cr.Msg.GetJobId()); err != nil {
		t.Fatal(err)
	}
	if st := get(id); st.GetState() != apiv1.GameserverInstanceState_GAMESERVER_INSTANCE_STATE_UPDATE_FAILED || !strings.Contains(st.GetError(), "outcome unknown") {
		t.Fatalf("stale update not recovered: %v %q", st.GetState(), st.GetError())
	}
	if _, err := api.RestartInstance(op, connect.NewRequest(&apiv1.GameserverInstanceActionRequest{Id: id})); err != nil {
		t.Fatalf("restart after recovery: %v", err)
	}

	// Console command.
	cc, err := api.SendConsoleCommand(op, connect.NewRequest(&apiv1.SendGameserverConsoleCommandRequest{Id: id, Command: "list"}))
	if err != nil || !strings.Contains(cc.Msg.GetOutput(), "steve") {
		t.Fatalf("console %v %v", cc, err)
	}
	if _, err := api.SendConsoleCommand(op, connect.NewRequest(&apiv1.SendGameserverConsoleCommandRequest{Id: id, Command: "say a\nstop"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("multi-line command: %v", err)
	}
	tk, err := api.CreateConsoleTicket(op, connect.NewRequest(&apiv1.CreateGameserverConsoleTicketRequest{Id: id}))
	if err != nil || !strings.HasPrefix(tk.Msg.GetTicket(), "zdgt_") || tk.Msg.GetPath() != ConsolePath {
		t.Fatalf("ticket %v %v", tk, err)
	}
	if _, err := api.CreateConsoleTicket(op, connect.NewRequest(&apiv1.CreateGameserverConsoleTicketRequest{Id: id, TailLines: 5000})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("tail: %v", err)
	}

	// Update check + game update.
	ck, err := api.CheckGameUpdates(op, connect.NewRequest(&apiv1.CheckGameUpdatesRequest{ServerId: server.String()}))
	if err != nil {
		t.Fatal(err)
	}
	waitJob(ck.Msg.GetJobId(), jobs.StateSucceeded)
	if inst := get(id); !inst.GetUpdateAvailable() || inst.GetLatestBuild() != "1.21.4" || inst.GetUpdateCheckedAt() == nil {
		t.Fatalf("after check %v", inst)
	}
	ug, err := api.UpdateGame(op, connect.NewRequest(&apiv1.UpdateGameRequest{Id: id, GameVersion: "1.21.4"}))
	if err != nil {
		t.Fatal(err)
	}
	waitJob(ug.Msg.GetJobId(), jobs.StateSucceeded)
	if inst := get(id); inst.GetGameVersion() != "1.21.4" || inst.GetInstalledBuild() != "1.21.4" || inst.GetState() != apiv1.GameserverInstanceState_GAMESERVER_INSTANCE_STATE_INSTALLED {
		t.Fatalf("after update %v", inst)
	}

	// Delete is a dangerous action: a plain API token and a stale session
	// are denied, the name must match.
	plainToken := auth.WithAPIToken(auth.WithPrincipal(ctx, auth.Principal{UserID: userID, Username: "alice", Role: auth.RoleOperator, MFA: true}),
		auth.APITokenInfo{ID: uuid.New()})
	stale := auth.WithPrincipal(ctx, auth.Principal{UserID: userID, Username: "alice", Role: auth.RoleOperator, MFA: true, MFAAt: time.Now().Add(-time.Hour)})
	for _, c := range []context.Context{plainToken, stale} {
		if _, err := api.DeleteInstance(c, connect.NewRequest(&apiv1.DeleteGameserverInstanceRequest{Id: id, ConfirmName: "mc1"})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("delete without fresh mfa: %v", err)
		}
	}
	if _, err := api.DeleteInstance(op, connect.NewRequest(&apiv1.DeleteGameserverInstanceRequest{Id: id, ConfirmName: "mc"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("delete without confirm: %v", err)
	}
	dangerousToken := auth.WithAPIToken(auth.WithPrincipal(ctx, auth.Principal{UserID: userID, Username: "alice", Role: auth.RoleOperator, MFA: true, MFAAt: time.Now()}),
		auth.APITokenInfo{ID: uuid.New(), Dangerous: true})
	dr, err := api.DeleteInstance(dangerousToken, connect.NewRequest(&apiv1.DeleteGameserverInstanceRequest{Id: id, ConfirmName: "mc1", RemoveData: true}))
	if err != nil {
		t.Fatal(err)
	}
	waitJob(dr.Msg.GetJobId(), jobs.StateSucceeded)
	if _, err := api.GetInstance(op, connect.NewRequest(&apiv1.GetGameserverInstanceRequest{Id: id})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("deleted: %v", err)
	}
	if len(agent.uninstall) != 1 || agent.uninstall[0] != "mc1" {
		t.Fatalf("uninstall %v", agent.uninstall)
	}

	// Audit trail: every state-changing call recorded with its result, no
	// secret values.
	rows, err := pool.Query(ctx, `SELECT action, result, details::text FROM audit_log WHERE action LIKE 'gameserver.%' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]map[string]int{}
	for rows.Next() {
		var action, result, details string
		if err := rows.Scan(&action, &result, &details); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(details, "hunter2") {
			t.Fatalf("secret in audit details of %s: %s", action, details)
		}
		if seen[action] == nil {
			seen[action] = map[string]int{}
		}
		seen[action][result]++
	}
	for _, want := range []struct{ action, result string }{
		{"gameserver.create", "ok"}, {"gameserver.create", "error"}, {"gameserver.start", "ok"}, {"gameserver.stop", "ok"},
		{"gameserver.restart", "ok"}, {"gameserver.update_settings", "ok"}, {"gameserver.update_settings", "error"},
		{"gameserver.console_command", "ok"}, {"gameserver.console_command", "error"}, {"gameserver.console_ticket.create", "ok"},
		{"gameserver.check_updates", "ok"}, {"gameserver.update_game", "ok"}, {"gameserver.delete", "ok"}, {"gameserver.delete", "error"},
		{"gameserver.delete", "denied"},
	} {
		if seen[want.action][want.result] == 0 {
			t.Errorf("missing audit %s/%s (have %v)", want.action, want.result, seen)
		}
	}
}
