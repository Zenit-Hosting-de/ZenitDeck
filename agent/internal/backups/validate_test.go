package backups

import (
	"errors"
	"strings"
	"testing"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

const (
	testJob  = "0190a000-0000-7000-8000-000000000001"
	testSnap = "0190a000-0000-7000-8000-0000000000aa"
)

func testService(t *testing.T, cfg Config, o Options) *Service {
	t.Helper()
	s, err := New(cfg, o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func validRepo() *agentv1.BackupRepository {
	return &agentv1.BackupRepository{
		JobId:      testJob,
		Engine:     agentv1.BackupEngine_BACKUP_ENGINE_BUILTIN,
		Encryption: &agentv1.BackupEncryption{Key: testKey(7)},
		S3: &agentv1.BackupS3Target{
			Endpoint: "https://s3.example.com", Bucket: "backups", Prefix: "zd/prod", Region: "eu-central-1",
			AccessKeyId: "AKIDEXAMPLE", SecretAccessKey: "secret/key+value",
		},
	}
}

func dirSource(label, p string, inc, exc []string) *agentv1.BackupSource {
	return &agentv1.BackupSource{Label: label, Source: &agentv1.BackupSource_Directory{Directory: &agentv1.BackupDirectorySource{Path: p, Include: inc, Exclude: exc}}}
}

func dbSource(label string, d *agentv1.BackupDatabaseSource) *agentv1.BackupSource {
	return &agentv1.BackupSource{Label: label, Source: &agentv1.BackupSource_Database{Database: d}}
}

func pg(name string) *agentv1.BackupDatabaseSource {
	return &agentv1.BackupDatabaseSource{Kind: agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_POSTGRES, Name: name, Host: "127.0.0.1", Port: 5432, Username: "backup", Password: "pg-secret-pw"}
}

func runAction(repo *agentv1.BackupRepository, src ...*agentv1.BackupSource) *agentv1.BackupAction {
	return &agentv1.BackupAction{Op: &agentv1.BackupAction_Run{Run: &agentv1.RunBackup{Repository: repo, SnapshotId: testSnap, Sources: src}}}
}

func TestValidateRunSources(t *testing.T) {
	s := testService(t, Config{AllowedRoots: []string{"/srv", "/etc"}, RestoreRoots: []string{"/var/restore"}}, Options{})
	mod := func(f func(r *agentv1.BackupRepository)) *agentv1.BackupRepository { r := validRepo(); f(r); return r }
	cases := []struct {
		name string
		a    *agentv1.BackupAction
		ok   bool
	}{
		{"dir ok", runAction(validRepo(), dirSource("dir:/srv/app", "/srv/app", []string{"*.conf", "data/*"}, []string{"cache", "*.tmp"})), true},
		{"db ok", runAction(validRepo(), dbSource("postgres:app", pg("app"))), true},
		{"no sources", runAction(validRepo()), false},
		{"outside roots", runAction(validRepo(), dirSource("x", "/root", nil, nil)), false},
		{"root prefix trick", runAction(validRepo(), dirSource("x", "/srvx/a", nil, nil)), false},
		{"relative path", runAction(validRepo(), dirSource("x", "srv/app", nil, nil)), false},
		{"dot dot", runAction(validRepo(), dirSource("x", "/srv/../root", nil, nil)), false},
		{"comma", runAction(validRepo(), dirSource("x", "/srv/a,b", nil, nil)), false},
		{"absolute pattern", runAction(validRepo(), dirSource("x", "/srv/a", nil, []string{"/etc"})), false},
		{"dotdot pattern", runAction(validRepo(), dirSource("x", "/srv/a", []string{"../x"}, nil)), false},
		{"bad glob", runAction(validRepo(), dirSource("x", "/srv/a", []string{"[a"}, nil)), false},
		{"doublestar", runAction(validRepo(), dirSource("x", "/srv/a", []string{"**/x"}, nil)), false},
		{"bad label", runAction(validRepo(), dirSource("-x", "/srv/a", nil, nil)), false},
		{"dup label", runAction(validRepo(), dirSource("x", "/srv/a", nil, nil), dirSource("x", "/srv/b", nil, nil)), false},
		{"db name injection", runAction(validRepo(), dbSource("db", pg("app; DROP"))), false},
		{"db name dash", runAction(validRepo(), dbSource("db", pg("--help"))), false},
		{"db host bad", runAction(validRepo(), dbSource("db", func() *agentv1.BackupDatabaseSource { d := pg("a"); d.Host = "h -x"; return d }())), false},
		{"db pw newline", runAction(validRepo(), dbSource("db", func() *agentv1.BackupDatabaseSource { d := pg("a"); d.Password = "a\nb"; return d }())), false},
		{"db kind", runAction(validRepo(), dbSource("db", &agentv1.BackupDatabaseSource{Name: "a"})), false},
		{"short key", runAction(mod(func(r *agentv1.BackupRepository) { r.Encryption.Key = []byte("x") }), dirSource("x", "/srv/a", nil, nil)), false},
		{"bad job", runAction(mod(func(r *agentv1.BackupRepository) { r.JobId = "../x" }), dirSource("x", "/srv/a", nil, nil)), false},
		{"http endpoint", runAction(mod(func(r *agentv1.BackupRepository) { r.S3.Endpoint = "http://s3" }), dirSource("x", "/srv/a", nil, nil)), false},
		{"bucket", runAction(mod(func(r *agentv1.BackupRepository) { r.S3.Bucket = "a/b" }), dirSource("x", "/srv/a", nil, nil)), false},
		{"prefix dotdot", runAction(mod(func(r *agentv1.BackupRepository) { r.S3.Prefix = "a/../b" }), dirSource("x", "/srv/a", nil, nil)), false},
		{"prefix slash", runAction(mod(func(r *agentv1.BackupRepository) { r.S3.Prefix = "/a" }), dirSource("x", "/srv/a", nil, nil)), false},
		{"secret control", runAction(mod(func(r *agentv1.BackupRepository) { r.S3.SecretAccessKey = "a\x00" }), dirSource("x", "/srv/a", nil, nil)), false},
		{"bad snapshot id", &agentv1.BackupAction{Op: &agentv1.BackupAction_Run{Run: &agentv1.RunBackup{Repository: validRepo(), SnapshotId: "x", Sources: []*agentv1.BackupSource{dirSource("x", "/srv/a", nil, nil)}}}}, false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := s.ValidateAction(tc.a)
			if (err == nil) != tc.ok {
				t.Fatalf("err=%v, want ok=%v", err, tc.ok)
			}
			if err != nil && !errors.Is(err, ErrInvalid) {
				t.Fatalf("error does not wrap ErrInvalid: %v", err)
			}
			if err != nil && (strings.Contains(err.Error(), "secret/key+value") || strings.Contains(err.Error(), "pg-secret-pw")) {
				t.Fatalf("secret in validation error: %v", err)
			}
		})
	}
}

func TestValidateRestoreAndPrune(t *testing.T) {
	no := false
	s := testService(t, Config{AllowedRoots: []string{"/srv"}, RestoreRoots: []string{"/var/restore"}}, Options{})
	sNoDB := testService(t, Config{AllowedRoots: []string{"/srv"}, AllowDatabases: &no}, Options{})
	restore := func(target string, labels []string, dbs ...*agentv1.BackupDatabaseRestore) *agentv1.BackupAction {
		return &agentv1.BackupAction{Op: &agentv1.BackupAction_Restore{Restore: &agentv1.RestoreBackup{Repository: validRepo(), SnapshotId: testSnap, TargetPath: target, SourceLabels: labels, Databases: dbs}}}
	}
	dbr := func(label, name string, create bool) *agentv1.BackupDatabaseRestore {
		return &agentv1.BackupDatabaseRestore{SourceLabel: label, Target: pg(name), Create: create}
	}
	prune := func(r *agentv1.BackupRetention) *agentv1.BackupAction {
		return &agentv1.BackupAction{Op: &agentv1.BackupAction_Prune{Prune: &agentv1.PruneBackups{Repository: validRepo(), Retention: r}}}
	}
	cases := []struct {
		name string
		svc  *Service
		a    *agentv1.BackupAction
		ok   bool
	}{
		{"dir restore", s, restore("/var/restore/app", nil), true},
		{"restore root itself", s, restore("/var/restore", nil), false},
		{"restore outside", s, restore("/etc/x", nil), false},
		{"restore traversal", s, restore("/var/restore/../../etc", nil), false},
		{"nothing", s, restore("", nil), false},
		{"labels without target", s, restore("", []string{"x"}, dbr("db", "app", false)), false},
		{"db restore", s, restore("", nil, dbr("postgres:app", "app_restored", true)), true},
		{"db create needs identifier", s, restore("", nil, dbr("postgres:app", "app-restored", true)), false},
		{"db restore existing dash ok", s, restore("", nil, dbr("postgres:app", "app-restored", false)), true},
		{"db disabled", sNoDB, restore("", nil, dbr("postgres:app", "app", false)), false},
		{"restic snapshot id", s, &agentv1.BackupAction{Op: &agentv1.BackupAction_Restore{Restore: &agentv1.RestoreBackup{Repository: validRepo(), SnapshotId: "4bba301e", TargetPath: "/var/restore/a"}}}, true},
		{"prune ok", s, prune(&agentv1.BackupRetention{KeepDaily: 7}), true},
		{"prune keeps nothing", s, prune(&agentv1.BackupRetention{}), false},
		{"prune nil", s, prune(nil), false},
		{"prune too large", s, prune(&agentv1.BackupRetention{KeepLast: 100000}), false},
		{"restore test create", s, &agentv1.BackupAction{Op: &agentv1.BackupAction_RestoreTest{RestoreTest: &agentv1.BackupRestoreTest{Repository: validRepo(), SnapshotId: testSnap, Databases: []*agentv1.BackupDatabaseRestore{dbr("db", "x", true)}}}}, false},
		{"restore test no name", s, &agentv1.BackupAction{Op: &agentv1.BackupAction_RestoreTest{RestoreTest: &agentv1.BackupRestoreTest{Repository: validRepo(), SnapshotId: testSnap, Databases: []*agentv1.BackupDatabaseRestore{dbr("db", "", false)}}}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.svc.ValidateAction(tc.a)
			if (err == nil) != tc.ok {
				t.Fatalf("err=%v, want ok=%v", err, tc.ok)
			}
		})
	}
}

func TestConfigValidate(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		ok   bool
	}{
		{"defaults", Config{}, true},
		{"root slash", Config{AllowedRoots: []string{"/"}}, false},
		{"relative root", Config{RestoreRoots: []string{"srv"}}, false},
		{"restic none", Config{ResticPath: "none"}, true},
		{"restic shell", Config{ResticPath: "restic; rm"}, false},
		{"unknown tool", Config{Tools: map[string]string{"bash": "/bin/bash"}}, false},
		{"tool relative", Config{Tools: map[string]string{"pg_dump": "pg_dump"}}, false},
		{"part size small", Config{PartSize: 1024}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(tc.cfg, Options{})
			if (err == nil) != tc.ok {
				t.Fatalf("err=%v want ok=%v", err, tc.ok)
			}
		})
	}
}
