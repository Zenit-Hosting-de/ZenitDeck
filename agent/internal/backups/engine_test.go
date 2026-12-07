package backups

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// fakeRunner records commands and answers them with handler functions by
// binary base name.
type fakeRunner struct {
	mu       sync.Mutex
	calls    []Cmd
	stdins   map[string][]byte
	handlers map[string]func(c Cmd) error
	paths    map[string]string
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{handlers: map[string]func(Cmd) error{}, stdins: map[string][]byte{}, paths: map[string]string{}}
}

func (f *fakeRunner) Run(ctx context.Context, c Cmd) error {
	name := filepath.Base(c.Path)
	var in []byte
	if c.Stdin != nil {
		in, _ = io.ReadAll(c.Stdin)
	}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	if in != nil {
		f.stdins[name+" "+strings.Join(c.Args, " ")] = in
	}
	h := f.handlers[name]
	f.mu.Unlock()
	if h == nil {
		return &ExitError{Code: 127}
	}
	if c.Stdin != nil {
		c.Stdin = bytes.NewReader(in)
	}
	return h(c)
}

func (f *fakeRunner) LookPath(name string) (string, error) {
	if p, ok := f.paths[name]; ok {
		return p, nil
	}
	return "", fmt.Errorf("%s not found", name)
}

func (f *fakeRunner) callsOf(name string) []Cmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Cmd
	for _, c := range f.calls {
		if filepath.Base(c.Path) == name {
			out = append(out, c)
		}
	}
	return out
}

func newBuiltinSetup(t *testing.T) (*Service, *fakeS3, *fakeRunner, string, string) {
	t.Helper()
	f := newFakeS3(t)
	r := newFakeRunner()
	base := t.TempDir()
	srcRoot := filepath.Join(base, "srv")
	restoreRoot := filepath.Join(base, "restore")
	os.MkdirAll(srcRoot, 0o755)
	os.MkdirAll(restoreRoot, 0o755)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	s := testService(t, Config{
		AllowedRoots: []string{srcRoot}, RestoreRoots: []string{restoreRoot}, StagingDir: filepath.Join(base, "staging"),
		ResticPath: "none", AllowHTTPEndpoints: true, PartSize: MinPartSize,
	}, Options{Runner: r, Hostname: func() string { return "web1" }, Now: func() time.Time { return now }})
	return s, f, r, srcRoot, restoreRoot
}

func builtinRepo(f *fakeS3) *agentv1.BackupRepository {
	return &agentv1.BackupRepository{
		JobId: testJob, Engine: agentv1.BackupEngine_BACKUP_ENGINE_BUILTIN, Encryption: &agentv1.BackupEncryption{Key: testKey(9)},
		S3: &agentv1.BackupS3Target{Endpoint: f.endpoint(), Bucket: f.bucket, Prefix: "zd", AccessKeyId: f.accessKey, SecretAccessKey: "s3-secret-value", PathStyle: true},
	}
}

func noProgress(string, uint32) {}

func TestBuiltinEndToEnd(t *testing.T) {
	s, f, r, srcRoot, restoreRoot := newBuiltinSetup(t)
	app := filepath.Join(srcRoot, "app")
	os.MkdirAll(filepath.Join(app, "data"), 0o755)
	os.MkdirAll(filepath.Join(app, "cache"), 0o755)
	os.WriteFile(filepath.Join(app, "data", "a.txt"), []byte("alpha"), 0o644)
	os.WriteFile(filepath.Join(app, "cache", "c.txt"), []byte("cache"), 0o644)
	big := bytes.Repeat([]byte("0123456789"), 700_000) // > part size
	os.WriteFile(filepath.Join(app, "big.bin"), big, 0o600)

	dump := "CREATE TABLE t(x int);\nINSERT INTO t VALUES (1);\n"
	r.paths["pg_dump"], r.paths["psql"], r.paths["createdb"], r.paths["dropdb"] = "/usr/bin/pg_dump", "/usr/bin/psql", "/usr/bin/createdb", "/usr/bin/dropdb"
	r.handlers["pg_dump"] = func(c Cmd) error { _, err := io.WriteString(c.Stdout, dump); return err }
	r.handlers["psql"] = func(c Cmd) error { return nil }
	r.handlers["createdb"] = func(c Cmd) error { return nil }
	r.handlers["dropdb"] = func(c Cmd) error { return nil }

	repo := builtinRepo(f)
	ctx := context.Background()
	run := &agentv1.RunBackup{Repository: repo, SnapshotId: testSnap, Sources: []*agentv1.BackupSource{
		dirSource("dir:app", app, nil, []string{"cache"}),
		dbSource("postgres:app", pg("app")),
	}}
	if err := s.ValidateAction(&agentv1.BackupAction{Op: &agentv1.BackupAction_Run{Run: run}}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Run(ctx, run, noProgress)
	if err != nil {
		t.Fatal(err)
	}
	if res.GetEngine() != agentv1.BackupEngine_BACKUP_ENGINE_BUILTIN || res.GetFiles() != 3 || len(res.GetSources()) != 2 {
		t.Fatalf("unexpected result %v", res)
	}
	// Nothing in the bucket is readable plaintext.
	for _, k := range f.keys() {
		if !strings.HasPrefix(k, "zd/"+testJob+"/snapshots/"+testSnap+"/") {
			t.Fatalf("unexpected key %s", k)
		}
		v := f.get(k)
		if bytes.Contains(v, []byte("alpha")) || bytes.Contains(v, []byte("CREATE TABLE")) || bytes.Contains(v, []byte("a.txt")) {
			t.Fatalf("plaintext in %s", k)
		}
	}
	// pg_dump got the password via environment, not argv.
	for _, c := range r.callsOf("pg_dump") {
		if strings.Contains(strings.Join(c.Args, " "), "pg-secret-pw") {
			t.Fatal("password in argv")
		}
		if !contains(c.Env, "PGPASSWORD=pg-secret-pw") {
			t.Fatal("password not in env")
		}
	}

	list, err := s.List(ctx, &agentv1.ListBackupSnapshots{Repository: repo})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.GetSnapshots()) != 1 || list.GetSnapshots()[0].GetId() != testSnap || list.GetSnapshots()[0].GetHostname() != "web1" {
		t.Fatalf("unexpected list %v", list)
	}

	rt, err := s.RestoreTest(ctx, &agentv1.BackupRestoreTest{Repository: repo, SnapshotId: testSnap,
		Databases: []*agentv1.BackupDatabaseRestore{{SourceLabel: "postgres:app", Target: pg("")}}}, noProgress)
	if err != nil {
		t.Fatal(err)
	}
	if !rt.GetOk() || rt.GetFilesVerified() != 3 {
		t.Fatalf("restore test failed: %v", rt)
	}
	// The temporary database was created, loaded with the dump and dropped.
	creates, drops := r.callsOf("createdb"), r.callsOf("dropdb")
	if len(creates) != 1 || len(drops) != 1 {
		t.Fatalf("createdb %d dropdb %d", len(creates), len(drops))
	}
	tmpName := creates[0].Args[len(creates[0].Args)-1]
	if !strings.HasPrefix(tmpName, "zd_restore_test_") || drops[0].Args[len(drops[0].Args)-1] != tmpName {
		t.Fatalf("temp db %q", tmpName)
	}
	if got := r.stdins["psql "+strings.Join(restoreArgs(pg(tmpName), &dbConn{}, tmpName), " ")]; string(got) != dump {
		t.Fatalf("psql got %q", got)
	}
	// Staging directory is clean again (no option files, no test dirs).
	if ents, _ := os.ReadDir(s.cfg.StagingDir); len(ents) != 0 {
		t.Fatalf("staging not cleaned: %v", ents)
	}

	target := filepath.Join(restoreRoot, "app")
	rr, err := s.Restore(ctx, &agentv1.RestoreBackup{Repository: repo, SnapshotId: testSnap, TargetPath: target}, noProgress)
	if err != nil {
		t.Fatal(err)
	}
	if rr.GetFiles() != 2 {
		t.Fatalf("restored %d files", rr.GetFiles())
	}
	if b, _ := os.ReadFile(filepath.Join(target, "big.bin")); !bytes.Equal(b, big) {
		t.Fatal("big file differs")
	}
	if _, err := os.Stat(filepath.Join(target, "cache")); err == nil {
		t.Fatal("excluded dir restored")
	}
	// Second restore into the now non-empty target needs overwrite.
	if _, err := s.Restore(ctx, &agentv1.RestoreBackup{Repository: repo, SnapshotId: testSnap, TargetPath: target}, noProgress); err == nil {
		t.Fatal("restore into non-empty target without overwrite")
	}
	if _, err := s.Restore(ctx, &agentv1.RestoreBackup{Repository: repo, SnapshotId: testSnap, TargetPath: target, Overwrite: true}, noProgress); err != nil {
		t.Fatal(err)
	}

	// Corrupt the directory object: the restore test reports it.
	key := "zd/" + testJob + "/snapshots/" + testSnap + "/0.tar.gz.enc"
	obj := append([]byte{}, f.get(key)...)
	obj[len(obj)/2] ^= 0xff
	f.set(key, obj)
	rt, err = s.RestoreTest(ctx, &agentv1.BackupRestoreTest{Repository: repo, SnapshotId: testSnap}, noProgress)
	if err != nil {
		t.Fatal(err)
	}
	if rt.GetOk() {
		t.Fatal("restore test passed on corrupted data")
	}

	// Wrong key: the manifest cannot be read.
	wrong := builtinRepo(f)
	wrong.Encryption.Key = testKey(10)
	rt, err = s.RestoreTest(ctx, &agentv1.BackupRestoreTest{Repository: wrong, SnapshotId: testSnap}, noProgress)
	if err != nil || rt.GetOk() {
		t.Fatalf("wrong key: %v %v", rt, err)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestBuiltinFailedRunLeavesNoSnapshot(t *testing.T) {
	s, f, r, srcRoot, _ := newBuiltinSetup(t)
	os.WriteFile(filepath.Join(srcRoot, "x"), []byte("x"), 0o600)
	r.paths["pg_dump"] = "/usr/bin/pg_dump"
	r.handlers["pg_dump"] = func(c Cmd) error {
		fmt.Fprint(c.Stderr, "FATAL: password authentication failed (password pg-secret-pw)")
		return &ExitError{Code: 1}
	}
	_, err := s.Run(context.Background(), &agentv1.RunBackup{Repository: builtinRepo(f), SnapshotId: testSnap, Sources: []*agentv1.BackupSource{
		dirSource("dir", srcRoot, nil, nil), dbSource("db", pg("app")),
	}}, noProgress)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "pg-secret-pw") || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("error not redacted: %v", err)
	}
	if keys := f.keys(); len(keys) != 0 {
		t.Fatalf("objects left behind: %v", keys)
	}
}

func TestBuiltinPrune(t *testing.T) {
	s, f, _, srcRoot, _ := newBuiltinSetup(t)
	os.WriteFile(filepath.Join(srcRoot, "x"), []byte("x"), 0o600)
	repo := builtinRepo(f)
	// UUIDv7 ids: one per day.
	var ids []string
	for d := 0; d < 5; d++ {
		ms := time.Date(2026, 11, 1+d, 3, 0, 0, 0, time.UTC).UnixMilli()
		id := fmt.Sprintf("%08x-%04x-7000-8000-%012x", ms>>16, ms&0xffff, d)
		ids = append(ids, id)
		if _, err := s.Run(context.Background(), &agentv1.RunBackup{Repository: repo, SnapshotId: id, Sources: []*agentv1.BackupSource{dirSource("d", srcRoot, nil, nil)}}, noProgress); err != nil {
			t.Fatal(err)
		}
	}
	res, err := s.Prune(context.Background(), &agentv1.PruneBackups{Repository: repo, Retention: &agentv1.BackupRetention{KeepLast: 2}, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.GetRemoved()) != 3 || len(f.keys()) != 15 {
		t.Fatalf("dry run: %v, %d keys", res, len(f.keys()))
	}
	res, err = s.Prune(context.Background(), &agentv1.PruneBackups{Repository: repo, Retention: &agentv1.BackupRetention{KeepLast: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.GetKept(), ",") != ids[4]+","+ids[3] || len(f.keys()) != 6 {
		t.Fatalf("prune: %v, keys %v", res, f.keys())
	}
}

func TestApplyRetention(t *testing.T) {
	day := func(d, h int) time.Time { return time.Date(2026, 1, d, h, 0, 0, 0, time.UTC) }
	var snaps []SnapshotTime
	for d := 1; d <= 20; d++ {
		snaps = append(snaps, SnapshotTime{ID: fmt.Sprintf("d%02d-a", d), Time: day(d, 1)}, SnapshotTime{ID: fmt.Sprintf("d%02d-b", d), Time: day(d, 13)})
	}
	cases := []struct {
		name string
		r    *agentv1.BackupRetention
		keep int
	}{
		{"last 3", &agentv1.BackupRetention{KeepLast: 3}, 3},
		{"daily 7", &agentv1.BackupRetention{KeepDaily: 7}, 7},
		{"last 3 + daily 7", &agentv1.BackupRetention{KeepLast: 3, KeepDaily: 7}, 8},
		{"weekly 2", &agentv1.BackupRetention{KeepWeekly: 2}, 2},
		{"monthly 5", &agentv1.BackupRetention{KeepMonthly: 5}, 1},
		{"more than exist", &agentv1.BackupRetention{KeepLast: 100}, 40},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keep, remove := ApplyRetention(snaps, tc.r)
			if len(keep) != tc.keep || len(keep)+len(remove) != len(snaps) {
				t.Fatalf("keep %d remove %d", len(keep), len(remove))
			}
			if keep[0].ID != "d20-b" {
				t.Fatalf("newest not kept: %v", keep[0])
			}
		})
	}
}
