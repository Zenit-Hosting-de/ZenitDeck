package containersapi

import (
	"bytes"
	"context"
	"strings"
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
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/containers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/crypto"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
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

// TestIntegrationCompose runs the stack library against PostgreSQL:
// create/update with sealed environment, the privileged override, deploy as a
// job (engine running, simulated agent), stop, delete and the audit trail.
func TestIntegrationCompose(t *testing.T) {
	pool := startDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := quietLog()

	server := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO servers (id, name, status) VALUES ($1, 'docker-1', 'online')`, server); err != nil {
		t.Fatal(err)
	}
	userID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, username, password_hash, role) VALUES ($1, 'alice', 'x', 'admin')`, userID); err != nil {
		t.Fatal(err)
	}
	kek, err := crypto.NewKEK(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	sealer := crypto.NewSealer(kek)
	cfg := containers.DefaultConfig()

	var composeUps []*agentv1.ComposeUp
	gw := &fakeGW{connected: true, answer: func(a *agentv1.ContainerAction) (*agentv1.ActionResult, error) {
		r := &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK}
		switch {
		case a.GetComposeUp() != nil:
			composeUps = append(composeUps, a.GetComposeUp())
			r.Result = &agentv1.ActionResult_ComposeResult{ComposeResult: &agentv1.ComposeResult{Project: a.GetComposeUp().GetProject(), Output: "Container shop-web-1 Started"}}
		case a.GetComposeDown() != nil, a.GetComposePs() != nil:
			r.Result = &agentv1.ActionResult_ComposeResult{ComposeResult: &agentv1.ComposeResult{Project: "shop",
				Services: []*agentv1.ComposeService{{Service: "web", ContainerName: "shop-web-1", State: "running"}}}}
		default:
			return defaultAnswer(a)
		}
		return r, nil
	}}
	svc, err := containers.NewService(&containers.GatewayAgent{GW: gw, Codec: containers.ProtoCodec{}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	jcfg := jobs.DefaultConfig()
	jcfg.PollInterval = jobs.Duration{Duration: 200 * time.Millisecond}
	engine, err := jobs.New(pool, jcfg, log)
	if err != nil {
		t.Fatal(err)
	}
	lib, err := containers.NewLibrary(pool, sealer, engine, cfg)
	if err != nil {
		t.Fatal(err)
	}
	runner := containers.NewRunner(lib, svc, containers.PGServerLister{DB: pool}, log)
	if err := runner.RegisterJobs(engine); err != nil {
		t.Fatal(err)
	}
	go func() { _ = engine.Run(ctx) }()

	al := audit.New(pool, log)
	api, err := New(Options{Service: svc, Library: lib, Runner: runner, Jobs: engine, JobsDB: pool, Servers: sqlc.New(pool),
		Audit: al, FreshMFAWindow: 5 * time.Minute, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	admin := func(mfaAge time.Duration) context.Context {
		return auth.WithPrincipal(ctx, auth.Principal{UserID: userID, Username: "alice", Role: auth.RoleAdmin, MFA: true, MFAAt: time.Now().Add(-mfaAge)})
	}

	// Create with secrets.
	const yaml = "services:\n  web:\n    image: nginx:1.27\n    environment:\n      DB_PASSWORD: ${DB_PASSWORD}\n"
	cr, err := api.CreateStack(admin(time.Hour), connect.NewRequest(&apiv1.CreateComposeStackRequest{
		Name: "shop", ComposeYaml: yaml, Env: map[string]string{"DB_PASSWORD": "hunter2"}, TargetServerIds: []string{server.String()},
	}))
	if err != nil {
		t.Fatal(err)
	}
	st := cr.Msg.GetStack()
	if st.GetVersion() != 1 || strings.Join(st.GetEnvKeys(), ",") != "DB_PASSWORD" || st.GetPrivileged() {
		t.Fatalf("stack %v", st)
	}
	var envEnc []byte
	if err := pool.QueryRow(ctx, `SELECT env_enc FROM compose_stacks WHERE id = $1`, st.GetId()).Scan(&envEnc); err != nil {
		t.Fatal(err)
	}
	if len(envEnc) == 0 || bytes.Contains(envEnc, []byte("hunter2")) {
		t.Fatal("environment not sealed")
	}
	if _, err := api.CreateStack(admin(time.Hour), connect.NewRequest(&apiv1.CreateComposeStackRequest{Name: "shop", ComposeYaml: yaml})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("duplicate name: %v", err)
	}

	// Privileged override.
	priv := "services:\n  agent:\n    image: portainer/agent\n    volumes: ['/var/run/docker.sock:/var/run/docker.sock']\n"
	privTests := []struct {
		name  string
		allow bool
		age   time.Duration
		code  connect.Code
	}{
		{"no override", false, time.Minute, connect.CodeFailedPrecondition},
		{"stale mfa", true, time.Hour, connect.CodePermissionDenied},
		{"allowed", true, time.Minute, 0},
	}
	for _, tc := range privTests {
		_, err := api.CreateStack(admin(tc.age), connect.NewRequest(&apiv1.CreateComposeStackRequest{Name: "portainer", ComposeYaml: priv, AllowPrivileged: tc.allow}))
		if connect.CodeOf(err) != tc.code && (tc.code != 0 || err != nil) {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}

	// Update: version check and env merge.
	if _, err := api.UpdateStack(admin(time.Hour), connect.NewRequest(&apiv1.UpdateComposeStackRequest{Id: st.GetId(), ExpectedVersion: 5, ComposeYaml: yaml})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("stale version: %v", err)
	}
	ur, err := api.UpdateStack(admin(time.Hour), connect.NewRequest(&apiv1.UpdateComposeStackRequest{Id: st.GetId(), ExpectedVersion: 1, ComposeYaml: yaml,
		Env: map[string]string{"API_KEY": "k"}, TargetServerIds: []string{server.String()}}))
	if err != nil {
		t.Fatal(err)
	}
	if ur.Msg.GetStack().GetVersion() != 2 || strings.Join(ur.Msg.GetStack().GetEnvKeys(), ",") != "API_KEY,DB_PASSWORD" {
		t.Fatalf("updated %v", ur.Msg.GetStack())
	}

	// Deploy through the job engine.
	dr, err := api.DeployStack(admin(time.Hour), connect.NewRequest(&apiv1.DeployComposeStackRequest{Id: st.GetId(), Pull: true}))
	if err != nil {
		t.Fatal(err)
	}
	if len(dr.Msg.GetJobIds()) != 1 || dr.Msg.GetDeployments()[0].GetState() != containers.StatePending {
		t.Fatalf("deploy %v", dr.Msg)
	}
	jobID := uuid.MustParse(dr.Msg.GetJobIds()[0])
	deadline := time.Now().Add(20 * time.Second)
	for {
		rec, err := engine.Get(ctx, jobID)
		if err != nil {
			t.Fatal(err)
		}
		if jobs.State(rec.State).Final() {
			if rec.State != string(jobs.StateSucceeded) {
				t.Fatalf("job %s: %s", rec.State, rec.Error)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job still %s", rec.State)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(composeUps) != 1 || composeUps[0].GetProject() != "shop" || !composeUps[0].GetPull() || len(composeUps[0].GetEnv()) != 2 ||
		composeUps[0].GetEnv()[1].GetValue() != "hunter2" || !strings.HasPrefix(composeUps[0].GetComposeYaml(), "{") {
		t.Fatalf("compose up %v", composeUps)
	}
	lr, err := api.ListDeployments(admin(time.Hour), connect.NewRequest(&apiv1.ListComposeDeploymentsRequest{ServerId: server.String()}))
	if err != nil || len(lr.Msg.GetDeployments()) != 1 || lr.Msg.GetDeployments()[0].GetState() != containers.StateDeployed ||
		lr.Msg.GetDeployments()[0].GetLastDeployedAt() == nil || lr.Msg.GetDeployments()[0].GetStackVersion() != 2 {
		t.Fatalf("deployments %v %v", lr.Msg, err)
	}
	ps, err := api.ComposePs(admin(time.Hour), connect.NewRequest(&apiv1.ComposePsRequest{Id: st.GetId(), ServerId: server.String()}))
	if err != nil || len(ps.Msg.GetContainers()) != 1 || ps.Msg.GetContainers()[0].GetComposeService() != "web" {
		t.Fatalf("ps %v %v", ps, err)
	}

	// Stop without removing volumes is not a dangerous action.
	sr, err := api.StopStack(admin(time.Hour), connect.NewRequest(&apiv1.StopComposeStackRequest{Id: st.GetId(), ServerId: server.String()}))
	if err != nil || sr.Msg.GetDeployment().GetState() != containers.StateStopped {
		t.Fatalf("stop %v %v", sr, err)
	}

	// Dangerous actions (SECURITY.md 4.6): typed name plus a fresh second
	// factor (recent TOTP or an API token with the dangerous flag).
	token := func(dangerous bool) context.Context {
		p := auth.Principal{UserID: userID, Username: "alice", Role: auth.RoleAdmin, MFA: true}
		if dangerous {
			p.MFAAt = time.Now()
		}
		return auth.WithAPIToken(auth.WithPrincipal(ctx, p), auth.APITokenInfo{ID: uuid.New(), Dangerous: dangerous})
	}
	stopVolumes := func(c context.Context, confirm string) error {
		_, err := api.StopStack(c, connect.NewRequest(&apiv1.StopComposeStackRequest{Id: st.GetId(), ServerId: server.String(), RemoveVolumes: true, ConfirmName: confirm}))
		return err
	}
	deleteStack := func(c context.Context, confirm string) error {
		_, err := api.DeleteStack(c, connect.NewRequest(&apiv1.DeleteComposeStackRequest{Id: st.GetId(), ConfirmName: confirm}))
		return err
	}
	dangerTests := []struct {
		name string
		call func() error
		code connect.Code
	}{
		{"stop volumes without name", func() error { return stopVolumes(admin(time.Minute), "") }, connect.CodeInvalidArgument},
		{"stop volumes stale mfa", func() error { return stopVolumes(admin(time.Hour), "shop") }, connect.CodePermissionDenied},
		{"stop volumes plain token", func() error { return stopVolumes(token(false), "shop") }, connect.CodePermissionDenied},
		{"stop volumes dangerous token", func() error { return stopVolumes(token(true), "shop") }, 0},
		{"stop volumes fresh mfa", func() error { return stopVolumes(admin(time.Minute), "shop") }, 0},
		{"delete stale mfa", func() error { return deleteStack(admin(time.Hour), "shop") }, connect.CodePermissionDenied},
		{"delete plain token", func() error { return deleteStack(token(false), "shop") }, connect.CodePermissionDenied},
		{"delete wrong name", func() error { return deleteStack(admin(time.Minute), "x") }, connect.CodeInvalidArgument},
		{"delete dangerous token", func() error { return deleteStack(token(true), "shop") }, 0},
	}
	for _, tc := range dangerTests {
		err := tc.call()
		if connect.CodeOf(err) != tc.code && (tc.code != 0 || err != nil) {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if tc.code == connect.CodePermissionDenied && !strings.Contains(err.Error(), "fresh second factor required") {
			t.Fatalf("%s: message %v", tc.name, err)
		}
	}
	if _, err := api.GetStack(admin(time.Hour), connect.NewRequest(&apiv1.GetComposeStackRequest{Id: st.GetId()})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("get deleted: %v", err)
	}

	// Audit trail: every write, results recorded, no secret values.
	rows, err := pool.Query(ctx, `SELECT action, result, details::text FROM audit_log WHERE action LIKE 'compose.%' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var action, result, details string
		if err := rows.Scan(&action, &result, &details); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(details, "hunter2") {
			t.Fatalf("secret in audit details of %s: %s", action, details)
		}
		got = append(got, action+":"+result)
	}
	want := []string{
		"compose.stack.create:ok", "compose.stack.create:error", // duplicate name
		"compose.stack.create:error", "compose.stack.create:denied", "compose.stack.create:ok", // privileged
		"compose.stack.update:error", "compose.stack.update:ok", "compose.stack.deploy:ok", "compose.stack.stop:ok",
		"compose.stack.stop:error", "compose.stack.stop:denied", "compose.stack.stop:denied", "compose.stack.stop:ok", "compose.stack.stop:ok",
		"compose.stack.delete:denied", "compose.stack.delete:denied", "compose.stack.delete:error", "compose.stack.delete:ok",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("audit\n got %v\nwant %v", got, want)
	}
	if _, err := al.Verify(ctx); err != nil {
		t.Fatalf("audit chain: %v", err)
	}
}
