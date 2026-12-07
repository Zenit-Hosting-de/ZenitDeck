package accounts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/migrations"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

const timescaleImage = "timescale/timescaledb:2.17.2-pg16"

var (
	dbOnce    sync.Once
	dbPool    *pgxpool.Pool
	dbErr     error
	dbCleanup func()
)

func TestMain(m *testing.M) {
	code := m.Run()
	if dbCleanup != nil {
		dbCleanup()
	}
	os.Exit(code)
}

func testDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test (docker) skipped in -short mode")
	}
	testcontainers.SkipIfProviderIsNotHealthy(t)
	dbOnce.Do(func() {
		ctx := context.Background()
		ctr, err := postgres.Run(ctx, timescaleImage,
			postgres.WithDatabase("zenitdeck"), postgres.WithUsername("zenitdeck"), postgres.WithPassword("zenitdeck"),
			postgres.BasicWaitStrategies(),
		)
		if err != nil {
			dbErr = err
			if ctr != nil {
				_ = ctr.Terminate(ctx)
			}
			return
		}
		dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
		if err != nil {
			dbErr = err
			return
		}
		pool, err := pgxpool.New(ctx, dsn)
		if err != nil {
			dbErr = err
			return
		}
		db := stdlib.OpenDBFromPool(pool)
		p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
		if err == nil {
			_, err = p.Up(ctx)
		}
		_ = db.Close()
		if err != nil {
			dbErr = fmt.Errorf("migrations: %w", err)
			return
		}
		dbPool = pool
		dbCleanup = func() { pool.Close(); _ = ctr.Terminate(context.Background()) }
	})
	if dbErr != nil {
		t.Skipf("database container not available: %v", dbErr)
	}
	return dbPool
}

type integ struct {
	pool    *pgxpool.Pool
	q       *sqlc.Queries
	gw      *fakeGateway
	engine  *jobs.Engine
	syncer  *Syncer
	lib     *Library
	sweeper *Sweeper
	clock   *testClock
	actor   Actor
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newInteg(t *testing.T) *integ {
	t.Helper()
	pool := testDB(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	jc := jobs.DefaultConfig()
	jc.InstanceID = "accounts-test"
	engine, err := jobs.New(pool, jc, log)
	if err != nil {
		t.Fatal(err)
	}
	clock := &testClock{t: time.Now().UTC()}
	gw := newFakeGateway()
	agent, err := NewAgent(gw, fakeProto{})
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	q := sqlc.New(pool)
	syncer, err := NewSyncer(q, agent, cfg, log, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := syncer.Register(engine); err != nil {
		t.Fatal(err)
	}
	al := audit.New(pool, log)
	lib, err := NewLibrary(pool, al, engine, syncer, cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	lib.SetClock(clock.Now)
	sw, err := NewSweeper(pool, al, engine, cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	sw.SetClock(clock.Now)
	userID := uuid.New()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO users (id, username, password_hash, role) VALUES ($1, $2, 'x', 'operator')`, userID, "op-"+userID.String()[:8]); err != nil {
		t.Fatal(err)
	}
	return &integ{pool: pool, q: q, gw: gw, engine: engine, syncer: syncer, lib: lib, sweeper: sw, clock: clock,
		actor: Actor{UserID: userID, Username: "op-" + userID.String()[:8], IP: "192.0.2.1"}}
}

func (it *integ) server(t *testing.T, name string, connected bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := it.pool.Exec(context.Background(), `INSERT INTO servers (id, name) VALUES ($1, $2)`, id, name+"-"+id.String()[:8]); err != nil {
		t.Fatal(err)
	}
	it.gw.add(id, connected)
	return id
}

func (it *integ) cluster(t *testing.T, members ...uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	ctx := context.Background()
	if _, err := it.pool.Exec(ctx, `INSERT INTO logical_clusters (id, name) VALUES ($1, $2)`, id, "c-"+id.String()[:8]); err != nil {
		t.Fatal(err)
	}
	for _, m := range members {
		if _, err := it.pool.Exec(ctx, `INSERT INTO logical_cluster_members (cluster_id, server_id) VALUES ($1, $2)`, id, m); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func (it *integ) createKey(t *testing.T, name, line string, exp *time.Time) sqlc.SshKey {
	t.Helper()
	k, err := it.lib.CreateKey(context.Background(), it.actor, CreateKeyInput{Name: name, PublicKey: line, ExpiresAt: exp})
	if err != nil {
		t.Fatalf("create key %s: %v", name, err)
	}
	return k
}

func (it *integ) jobsFor(t *testing.T, targetID uuid.UUID) []jobs.Record {
	t.Helper()
	recs, err := it.engine.List(context.Background(), jobs.ListFilter{Kind: KindSync, TargetID: targetID.String(), Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

func (it *integ) auditCount(t *testing.T, action, result string) int {
	t.Helper()
	var n int
	if err := it.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = $1 AND result = $2 AND actor = $3`,
		action, result, it.actor.Username).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// uniqueKeys returns fresh ed25519 lines (the library is shared between tests).
func uniqueKey(t *testing.T, comment string) string {
	t.Helper()
	pub, _, err := ed25519GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return authorizedLine(t, pub, comment)
}

func TestIntegrationLibrary(t *testing.T) {
	it := newInteg(t)
	ctx := context.Background()
	line := uniqueKey(t, "alice@laptop")
	suffix := uuid.NewString()[:8]

	k := it.createKey(t, "alice "+suffix, line, nil)
	if k.Type != "ssh-ed25519" || k.Comment != "alice@laptop" || k.Bits != 256 {
		t.Fatalf("stored key %+v", k)
	}

	tests := []struct {
		name    string
		in      CreateKeyInput
		wantErr error
		invalid bool
	}{
		{name: "duplicate fingerprint", in: CreateKeyInput{Name: "other " + suffix, PublicKey: line}, wantErr: ErrAlreadyExists},
		{name: "duplicate name", in: CreateKeyInput{Name: "alice " + suffix, PublicKey: uniqueKey(t, "")}, wantErr: ErrAlreadyExists},
		{name: "invalid key", in: CreateKeyInput{Name: "bad " + suffix, PublicKey: "ssh-ed25519 AAAA"}, invalid: true},
		{name: "options", in: CreateKeyInput{Name: "opt " + suffix, PublicKey: `command="id" ` + uniqueKey(t, "")}, invalid: true},
		{name: "unknown owner", in: CreateKeyInput{Name: "own " + suffix, PublicKey: uniqueKey(t, ""), Owner: uuid.NullUUID{UUID: uuid.New(), Valid: true}}, invalid: true},
		{name: "expiry in the past", in: CreateKeyInput{Name: "past " + suffix, PublicKey: uniqueKey(t, ""), ExpiresAt: ptr(it.clock.Now().Add(-time.Hour))}, invalid: true},
		{name: "bad name", in: CreateKeyInput{Name: "x;y", PublicKey: uniqueKey(t, "")}, invalid: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := it.lib.CreateKey(ctx, it.actor, tc.in)
			var ie *InvalidError
			switch {
			case tc.invalid && !errors.As(err, &ie):
				t.Fatalf("err = %v, want InvalidError", err)
			case tc.wantErr != nil && !errors.Is(err, tc.wantErr):
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
	if n := it.auditCount(t, AuditKeyCreate, audit.ResultError); n != len(tests) {
		t.Fatalf("failed creates audited: %d, want %d", n, len(tests))
	}
	if n := it.auditCount(t, AuditKeyCreate, audit.ResultOK); n != 1 {
		t.Fatalf("successful creates audited: %d", n)
	}

	// Owner and comment override.
	owned, err := it.lib.CreateKey(ctx, it.actor, CreateKeyInput{Name: "owned " + suffix, PublicKey: uniqueKey(t, "orig"),
		Owner: uuid.NullUUID{UUID: it.actor.UserID, Valid: true}, Comment: "  new  comment "})
	if err != nil {
		t.Fatal(err)
	}
	if owned.Comment != "new comment" {
		t.Fatalf("comment %q", owned.Comment)
	}
	list, err := it.lib.ListKeys(ctx, uuid.NullUUID{UUID: it.actor.UserID, Valid: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != owned.ID || list[0].OwnerUsername != it.actor.Username {
		t.Fatalf("owner filter: %+v", list)
	}
}

func TestIntegrationAssignmentsAndSync(t *testing.T) {
	it := newInteg(t)
	ctx := context.Background()
	s1, s2, s3 := it.server(t, "web-1", true), it.server(t, "web-2", true), it.server(t, "db", false)
	cl := it.cluster(t, s1, s2, s3)
	kA := it.createKey(t, "kA "+s1.String()[:8], uniqueKey(t, "a"), nil)
	kB := it.createKey(t, "kB "+s1.String()[:8], uniqueKey(t, "b"), nil)

	// Cluster assignment of kA for deploy, server assignment of kB on web-1.
	_, job1, err := it.lib.Assign(ctx, it.actor, kA.ID, Target{Kind: TargetCluster, ID: cl}, "deploy", false)
	if err != nil {
		t.Fatal(err)
	}
	if job1 == uuid.Nil || len(it.jobsFor(t, cl)) != 1 {
		t.Fatal("assign did not enqueue a sync job for the cluster")
	}
	if _, _, err := it.lib.Assign(ctx, it.actor, kB.ID, Target{Kind: TargetServer, ID: s1}, "deploy", true); err != nil {
		t.Fatal(err)
	}
	if len(it.jobsFor(t, s1)) != 0 {
		t.Fatal("no_sync enqueued a job")
	}

	errTests := []struct {
		name string
		key  uuid.UUID
		tg   Target
		user string
		want error
	}{
		{"duplicate", kA.ID, Target{TargetCluster, cl}, "deploy", ErrAlreadyExists},
		{"unknown key", uuid.New(), Target{TargetServer, s1}, "deploy", ErrNotFound},
		{"unknown server", kA.ID, Target{TargetServer, uuid.New()}, "deploy", ErrNotFound},
		{"unknown cluster", kA.ID, Target{TargetCluster, uuid.New()}, "deploy", ErrNotFound},
	}
	for _, tc := range errTests {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := it.lib.Assign(ctx, it.actor, tc.key, tc.tg, tc.user, true); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
	if _, _, err := it.lib.Assign(ctx, it.actor, kA.ID, Target{TargetServer, s1}, "Bad User", true); !errors.As(err, new(*InvalidError)) {
		t.Fatalf("invalid user: %v", err)
	}

	// Effective keys from the database.
	r := NewResolver(it.q, it.clock.Now)
	eff1, err := r.Effective(ctx, s1, "deploy")
	if err != nil {
		t.Fatal(err)
	}
	if got := Fingerprints(eff1); !slices.Equal(got, sortedStrings(kA.Fingerprint, kB.Fingerprint)) {
		t.Fatalf("web-1 effective %v", got)
	}
	eff2, _ := r.Effective(ctx, s2, "deploy")
	if got := Fingerprints(eff2); !slices.Equal(got, []string{kA.Fingerprint}) {
		t.Fatalf("web-2 effective %v", got)
	}

	// Run the cluster sync job payload.
	rec, err := it.engine.Get(ctx, job1)
	if err != nil {
		t.Fatal(err)
	}
	var p SyncPayload
	if err := jsonUnmarshal(rec.Payload, &p); err != nil {
		t.Fatal(err)
	}
	res, err := it.syncer.Sync(ctx, p, Meta{RequestedBy: "test"}, &discardOutput{})
	if err != nil {
		t.Fatal(err)
	}
	if res.OK != 2 || res.Offline != 1 {
		t.Fatalf("sync result %+v", res)
	}
	if got := it.gw.server(s1).managed["deploy"]; len(got) != 2 {
		t.Fatalf("web-1 managed %v", got)
	}
	st, err := it.q.GetSSHKeySyncState(ctx, sqlc.GetSSHKeySyncStateParams{ServerID: s2, UnixUser: "deploy"})
	if err != nil || !slices.Equal(st.Fingerprints, []string{kA.Fingerprint}) {
		t.Fatalf("sync state web-2: %+v %v", st, err)
	}

	// Listing with filters and names.
	as, err := it.lib.ListAssignments(ctx, AssignmentFilter{Target: Target{TargetCluster, cl}})
	if err != nil || len(as) != 1 || as[0].KeyID != kA.ID || as[0].TargetName == "" {
		t.Fatalf("list assignments: %+v %v", as, err)
	}

	// Unassign: the next sync clears web-2's block (previous push known).
	if _, err := it.lib.Unassign(ctx, it.actor, kA.ID, Target{TargetCluster, cl}, "deploy", true); err != nil {
		t.Fatal(err)
	}
	if _, err := it.lib.Unassign(ctx, it.actor, kA.ID, Target{TargetCluster, cl}, "deploy", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second unassign: %v", err)
	}
	if _, err := it.syncer.Sync(ctx, SyncPayload{TargetKind: TargetCluster, TargetID: cl}, Meta{}, &discardOutput{}); err != nil {
		t.Fatal(err)
	}
	if _, still := it.gw.server(s2).managed["deploy"]; still {
		t.Fatal("web-2 block not cleared after unassign")
	}
	if got := it.gw.server(s1).managed["deploy"]; len(got) != 1 {
		t.Fatalf("web-1 keeps its server key: %v", got)
	}

	// UpdateKey comment -> sync of the key's targets.
	newComment := "renamed"
	_, jobIDs, err := it.lib.UpdateKey(ctx, it.actor, UpdateKeyInput{ID: kB.ID, Comment: &newComment})
	if err != nil {
		t.Fatal(err)
	}
	if len(jobIDs) != 1 || len(it.jobsFor(t, s1)) != 1 {
		t.Fatalf("update jobs %v", jobIDs)
	}
	// Renaming only does not sync.
	newName := "kB renamed " + s1.String()[:8]
	if _, jobIDs, err = it.lib.UpdateKey(ctx, it.actor, UpdateKeyInput{ID: kB.ID, Name: &newName}); err != nil || len(jobIDs) != 0 {
		t.Fatalf("rename: %v %v", jobIDs, err)
	}

	// Deleting the server cascades its assignments.
	if _, err := it.pool.Exec(ctx, `DELETE FROM servers WHERE id = $1`, s1); err != nil {
		t.Fatal(err)
	}
	if as, _ := it.lib.ListAssignments(ctx, AssignmentFilter{KeyID: kB.ID}); len(as) != 0 {
		t.Fatalf("assignments of deleted server remain: %+v", as)
	}

	// Manual sync of a target and of an unknown target.
	if _, err := it.lib.Sync(ctx, it.actor, Target{TargetCluster, cl}, []string{"deploy"}); err != nil {
		t.Fatal(err)
	}
	if _, err := it.lib.Sync(ctx, it.actor, Target{TargetCluster, uuid.New()}, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("sync unknown: %v", err)
	}
	if n := it.auditCount(t, AuditKeySync, audit.ResultError); n != 1 {
		t.Fatalf("failed sync audited %d", n)
	}
}

func TestIntegrationSetServerKeys(t *testing.T) {
	it := newInteg(t)
	ctx := context.Background()
	s1 := it.server(t, "app", true)
	cl := it.cluster(t, s1)
	kLib := it.createKey(t, "lib "+s1.String()[:8], uniqueKey(t, "lib"), nil)
	kCl := it.createKey(t, "cl "+s1.String()[:8], uniqueKey(t, "cluster"), nil)
	if _, _, err := it.lib.Assign(ctx, it.actor, kCl.ID, Target{TargetCluster, cl}, "deploy", true); err != nil {
		t.Fatal(err)
	}
	inline := uniqueKey(t, "inline")
	res, err := it.lib.SetServerKeys(ctx, it.actor, s1, "deploy", []uuid.UUID{kLib.ID, kLib.ID}, []string{inline, inline})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Applied || len(res.Desired) != 3 {
		t.Fatalf("result %+v", res)
	}
	if got := it.gw.server(s1).managed["deploy"]; len(got) != 3 {
		t.Fatalf("pushed %v", got)
	}
	desired, last, err := it.lib.Desired(ctx, s1, "deploy")
	if err != nil || len(desired) != 3 || last == nil {
		t.Fatalf("desired %d last %v err %v", len(desired), last, err)
	}

	// Replacing with nothing keeps the cluster key only.
	res, err = it.lib.SetServerKeys(ctx, it.actor, s1, "deploy", nil, nil)
	if err != nil || !res.Applied || len(res.Desired) != 1 || res.Desired[0].Fingerprint != kCl.Fingerprint {
		t.Fatalf("replace: %+v %v", res, err)
	}

	errTests := []struct {
		name   string
		server uuid.UUID
		user   string
		ids    []uuid.UUID
		inline []string
		want   error
		inv    bool
	}{
		{name: "unknown server", server: uuid.New(), user: "deploy", want: ErrNotFound},
		{name: "unknown key", server: s1, user: "deploy", ids: []uuid.UUID{uuid.New()}, want: ErrNotFound},
		{name: "bad inline", server: s1, user: "deploy", inline: []string{"nope"}, inv: true},
		{name: "bad user", server: s1, user: "../x", inv: true},
	}
	for _, tc := range errTests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := it.lib.SetServerKeys(ctx, it.actor, tc.server, tc.user, tc.ids, tc.inline)
			if tc.inv && !errors.As(err, new(*InvalidError)) || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("err = %v", err)
			}
		})
	}

	// Offline server: stored but not applied.
	it.gw.server(s1).connected = false
	res, err = it.lib.SetServerKeys(ctx, it.actor, s1, "deploy", []uuid.UUID{kLib.ID}, nil)
	if err != nil || res.Applied || res.Error == "" {
		t.Fatalf("offline: %+v %v", res, err)
	}

	// Forget removes server-level state but keeps the cluster assignment.
	if err := it.lib.ForgetServerUser(ctx, s1, "deploy"); err != nil {
		t.Fatal(err)
	}
	desired, last, _ = it.lib.Desired(ctx, s1, "deploy")
	if len(desired) != 1 || last != nil {
		t.Fatalf("after forget: %d %v", len(desired), last)
	}
}

func TestIntegrationExpiry(t *testing.T) {
	it := newInteg(t)
	ctx := context.Background()
	s1 := it.server(t, "exp", true)
	cl := it.cluster(t, s1)
	soon := it.clock.Now().Add(time.Hour)
	kExp := it.createKey(t, "exp "+s1.String()[:8], uniqueKey(t, "exp"), &soon)
	kKeep := it.createKey(t, "keep "+s1.String()[:8], uniqueKey(t, "keep"), nil)
	for _, k := range []sqlc.SshKey{kExp, kKeep} {
		if _, _, err := it.lib.Assign(ctx, it.actor, k.ID, Target{TargetCluster, cl}, "deploy", true); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := it.lib.Assign(ctx, it.actor, kExp.ID, Target{TargetServer, s1}, "ops", true); err != nil {
		t.Fatal(err)
	}
	res, err := it.sweeper.SweepOnce(ctx)
	if err != nil || len(res.Keys) != 0 {
		t.Fatalf("early sweep: %+v %v", res, err)
	}

	it.clock.Add(2 * time.Hour)
	// Listing hides the expired key unless asked.
	all, _ := it.lib.ListKeys(ctx, uuid.NullUUID{}, true)
	visible, _ := it.lib.ListKeys(ctx, uuid.NullUUID{}, false)
	if !containsKey(all, kExp.ID) || containsKey(visible, kExp.ID) {
		t.Fatal("include_expired filter broken")
	}
	eff, _ := NewResolver(it.q, it.clock.Now).Effective(ctx, s1, "deploy")
	if got := Fingerprints(eff); !slices.Equal(got, []string{kKeep.Fingerprint}) {
		t.Fatalf("expired key still effective: %v", got)
	}
	// Assigning an expired key is refused.
	if _, _, err := it.lib.Assign(ctx, it.actor, kExp.ID, Target{TargetServer, s1}, "root", true); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("assign expired: %v", err)
	}

	res, err = it.sweeper.SweepOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(res.Keys, kExp.ID) || len(res.JobIDs) != 2 {
		t.Fatalf("sweep %+v", res)
	}
	clJobs, srvJobs := it.jobsFor(t, cl), it.jobsFor(t, s1)
	if len(clJobs) != 1 || len(srvJobs) != 1 {
		t.Fatalf("jobs cluster=%d server=%d", len(clJobs), len(srvJobs))
	}
	var p SyncPayload
	if err := jsonUnmarshal(srvJobs[0].Payload, &p); err != nil || p.Reason != "expiry" || !slices.Equal(p.UnixUsers, []string{"ops"}) {
		t.Fatalf("payload %+v %v", p, err)
	}
	var n int
	_ = it.pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action = $1 AND target_id = $2`, AuditKeyExpired, kExp.ID.String()).Scan(&n)
	if n != 1 {
		t.Fatalf("expiry audit entries %d", n)
	}
	// Second sweep: nothing new.
	res, err = it.sweeper.SweepOnce(ctx)
	if err != nil || slices.Contains(res.Keys, kExp.ID) {
		t.Fatalf("second sweep %+v %v", res, err)
	}

	// Extending the expiry resets the processed marker; expiring again is swept again.
	later := it.clock.Now().Add(time.Hour)
	if _, _, err := it.lib.UpdateKey(ctx, it.actor, UpdateKeyInput{ID: kExp.ID, ExpiresAt: &later, NoSync: true}); err != nil {
		t.Fatal(err)
	}
	it.clock.Add(2 * time.Hour)
	res, err = it.sweeper.SweepOnce(ctx)
	if err != nil || !slices.Contains(res.Keys, kExp.ID) {
		t.Fatalf("re-expired sweep %+v %v", res, err)
	}

	// Deleting a key removes its assignments and syncs the targets.
	jobIDs, err := it.lib.DeleteKey(ctx, it.actor, kKeep.ID, false)
	if err != nil || len(jobIDs) != 1 {
		t.Fatalf("delete: %v %v", jobIDs, err)
	}
	if _, err := it.lib.GetKey(ctx, kKeep.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get deleted: %v", err)
	}
	if _, err := it.lib.DeleteKey(ctx, it.actor, kKeep.ID, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete twice: %v", err)
	}
}

func containsKey(list []KeyView, id uuid.UUID) bool {
	for _, k := range list {
		if k.ID == id {
			return true
		}
	}
	return false
}

func sortedStrings(s ...string) []string {
	slices.Sort(s)
	return s
}

func ptr[T any](v T) *T { return &v }
