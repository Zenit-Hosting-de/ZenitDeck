package backups

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// fakeRestic simulates the restic CLI on top of fakeRunner.
type fakeRestic struct {
	inited bool
	snaps  []resticSnapshot
	n      int
	forgot []string
	pruned bool
}

func argValue(args []string, flag string) []string {
	var out []string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag {
			out = append(out, args[i+1])
		}
	}
	return out
}

func (f *fakeRestic) handle(c Cmd) error {
	args := c.Args
	for len(args) > 0 && args[0] == "-o" {
		args = args[2:]
	}
	switch args[0] {
	case "version":
		fmt.Fprintln(c.Stdout, "restic 0.17.3 compiled with go1.23 on linux/amd64")
	case "cat":
		if !f.inited {
			fmt.Fprintln(c.Stderr, "Fatal: repository does not exist: unable to open config file")
			return &ExitError{Code: 10}
		}
	case "init":
		f.inited = true
	case "backup":
		f.n++
		id := fmt.Sprintf("%064x", f.n)
		tags := append([]string(nil), argValue(args, "--tag")...)
		paths := []string{"/x"}
		if v := argValue(args, "--stdin-filename"); len(v) > 0 {
			paths = []string{"/" + v[0]}
		}
		f.snaps = append(f.snaps, resticSnapshot{ID: id, Time: time.Date(2026, 12, 1, 0, 0, f.n, 0, time.UTC), Hostname: "web1", Tags: tags, Paths: paths})
		fmt.Fprintln(c.Stdout, `{"message_type":"status","percent_done":0.5}`)
		fmt.Fprintf(c.Stdout, `{"message_type":"summary","snapshot_id":"%s","total_files_processed":2,"total_bytes_processed":10,"data_added":5}`+"\n", id)
	case "snapshots":
		return json.NewEncoder(c.Stdout).Encode(f.snaps)
	case "forget":
		f.forgot = append(f.forgot, args[2:]...)
	case "prune":
		f.pruned = true
	case "restore", "check", "dump":
	default:
		return &ExitError{Code: 1}
	}
	return nil
}

func TestResticEngine(t *testing.T) {
	r := newFakeRunner()
	fr := &fakeRestic{}
	r.paths["restic"] = "/usr/bin/restic"
	r.paths["pg_dump"] = "/usr/bin/pg_dump"
	r.handlers["restic"] = fr.handle
	base := t.TempDir()
	src := filepath.Join(base, "srv")
	os.MkdirAll(filepath.Join(src, "app"), 0o755)
	os.WriteFile(filepath.Join(src, "app", "a.conf"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(src, "app", "b.txt"), []byte("x"), 0o600)
	s := testService(t, Config{AllowedRoots: []string{src}, RestoreRoots: []string{filepath.Join(base, "restore")}, StagingDir: filepath.Join(base, "staging")},
		Options{Runner: r, Hostname: func() string { return "web1" }})
	repo := validRepo()
	repo.Engine = agentv1.BackupEngine_BACKUP_ENGINE_AUTO
	repo.S3.PathStyle = true
	ctx := context.Background()

	info, _ := s.Detect(ctx)
	if !info.GetResticAvailable() || info.GetResticVersion() != "0.17.3" || info.GetAutoEngine() != agentv1.BackupEngine_BACKUP_ENGINE_RESTIC {
		t.Fatalf("detect: %v", info)
	}

	res, err := s.Run(ctx, &agentv1.RunBackup{Repository: repo, SnapshotId: testSnap, Sources: []*agentv1.BackupSource{
		dirSource("dir:app", filepath.Join(src, "app"), nil, []string{"*.tmp"}),
		dirSource("conf", filepath.Join(src, "app"), []string{"*.conf"}, nil),
		dbSource("postgres:app", pg("app")),
	}}, noProgress)
	if err != nil {
		t.Fatal(err)
	}
	if res.GetEngine() != agentv1.BackupEngine_BACKUP_ENGINE_RESTIC || len(res.GetSources()) != 3 || res.GetFiles() != 6 {
		t.Fatalf("run: %v", res)
	}
	if !fr.inited {
		t.Fatal("repository not initialized")
	}
	pw, _ := ResticPassword(repo.GetEncryption().GetKey())
	secrets := []string{pw, "secret/key+value", "pg-secret-pw"}
	for _, c := range r.callsOf("restic") {
		if c.Args[0] == "version" {
			continue // no repository access, no secrets
		}
		argv := strings.Join(c.Args, " ")
		for _, sec := range secrets {
			if strings.Contains(argv, sec) {
				t.Fatalf("secret in restic argv: %s", argv)
			}
		}
		if !contains(c.Env, "RESTIC_PASSWORD="+pw) || !contains(c.Env, "AWS_SECRET_ACCESS_KEY=secret/key+value") ||
			!contains(c.Env, "RESTIC_REPOSITORY=s3:https://s3.example.com/backups/zd/prod/"+testJob) {
			t.Fatalf("restic env incomplete: %v", c.Env)
		}
		if c.Args[0] != "-o" || c.Args[1] != "s3.bucket-lookup=path" {
			t.Fatalf("path style option missing: %v", c.Args)
		}
	}
	var dbCall Cmd
	for _, c := range r.callsOf("restic") {
		if contains(c.Args, "--stdin-from-command") {
			dbCall = c
		}
	}
	if !contains(dbCall.Args, "/usr/bin/pg_dump") || !contains(dbCall.Env, "PGPASSWORD=pg-secret-pw") {
		t.Fatalf("db backup call: %v", dbCall.Args)
	}

	list, err := s.List(ctx, &agentv1.ListBackupSnapshots{Repository: repo})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.GetSnapshots()) != 1 || len(list.GetSnapshots()[0].GetSourceLabels()) != 3 || list.GetSnapshots()[0].GetId() != testSnap {
		t.Fatalf("list: %v", list)
	}

	target := filepath.Join(base, "restore", "app")
	os.MkdirAll(filepath.Join(base, "restore"), 0o755)
	if _, err := s.Restore(ctx, &agentv1.RestoreBackup{Repository: repo, SnapshotId: testSnap, TargetPath: target, SourceLabels: []string{"dir:app"}}, noProgress); err != nil {
		t.Fatal(err)
	}
	var restoreCall []string
	for _, c := range r.callsOf("restic") {
		if contains(c.Args, "restore") {
			restoreCall = c.Args
		}
	}
	if !strings.HasSuffix(strings.Join(restoreCall, " "), "restore --target "+target+" -- "+fr.snaps[0].ID+":"+filepath.Join(src, "app")) {
		t.Fatalf("restore call %v", restoreCall)
	}

	second := "0190a000-0000-7000-8000-0000000000bb"
	if _, err := s.Run(ctx, &agentv1.RunBackup{Repository: repo, SnapshotId: second, Sources: []*agentv1.BackupSource{dirSource("dir:app", filepath.Join(src, "app"), nil, nil)}}, noProgress); err != nil {
		t.Fatal(err)
	}
	pr, err := s.Prune(ctx, &agentv1.PruneBackups{Repository: repo, Retention: &agentv1.BackupRetention{KeepLast: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if len(pr.GetRemoved()) != 1 || pr.GetRemoved()[0] != testSnap || len(fr.forgot) != 3 || !fr.pruned {
		t.Fatalf("prune: %v forgot %v", pr, fr.forgot)
	}
}

func TestRunCaptureRedactsStderr(t *testing.T) {
	r := newFakeRunner()
	r.handlers["tool"] = func(c Cmd) error {
		io.WriteString(c.Stderr, "error: auth failed for key s3-secret-value and pw hunter22")
		return &ExitError{Code: 2}
	}
	err := runCapture(context.Background(), r, Cmd{Path: "/bin/tool"}, NewRedactor("s3-secret-value", "hunter22", "ab"), 1024)
	if err == nil || strings.Contains(err.Error(), "s3-secret-value") || strings.Contains(err.Error(), "hunter22") {
		t.Fatalf("not redacted: %v", err)
	}
	if !strings.Contains(err.Error(), "exit status 2") {
		t.Fatalf("exit code missing: %v", err)
	}
}

func TestMySQLOptionFile(t *testing.T) {
	dir := t.TempDir()
	d := &agentv1.BackupDatabaseSource{Kind: agentv1.BackupDatabaseKind_BACKUP_DATABASE_KIND_MARIADB, Name: "shop", Host: "db.local", Port: 3306, Username: "bk", Password: `p"a\ss`}
	c, err := newDBConn(d, dir)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(c.optFile)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("option file mode %v %v", fi, err)
	}
	data, _ := os.ReadFile(c.optFile)
	if !strings.Contains(string(data), `password="p\"a\\ss"`) {
		t.Fatalf("option file %q", data)
	}
	args := dumpArgs(d, c)
	if args[0] != "--defaults-extra-file="+c.optFile || strings.Contains(strings.Join(args, " "), "p\"a") || args[len(args)-1] != "shop" {
		t.Fatalf("args %v", args)
	}
	if toolsFor(d.GetKind()).dump != "mariadb-dump" {
		t.Fatal("wrong tool")
	}
	c.cleanup()
	if _, err := os.Stat(c.optFile); !os.IsNotExist(err) {
		t.Fatal("option file not removed")
	}
}
