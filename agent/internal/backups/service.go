package backups

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// ProgressFunc reports progress (message, percent 0..100; 0 = unknown).
type ProgressFunc func(msg string, percent uint32)

// Options are the dependencies of a Service.
type Options struct {
	// Runner starts external commands (default ExecRunner).
	Runner Runner
	// HTTPClient is used for S3 (default: a clone of the default transport).
	HTTPClient *http.Client
	// Hostname is recorded in snapshots (default os.Hostname).
	Hostname func() string
	Now      func() time.Time
	Log      *slog.Logger
}

// Service executes backup actions.
type Service struct {
	cfg      Config
	run      Runner
	hc       *http.Client
	hostname func() string
	now      func() time.Time
	log      *slog.Logger
}

// New validates cfg (after applying defaults) and returns a Service.
func New(cfg Config, o Options) (*Service, error) {
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if o.Runner == nil {
		o.Runner = ExecRunner{}
	}
	if o.HTTPClient == nil {
		o.HTTPClient = &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}
	}
	if o.Hostname == nil {
		o.Hostname = func() string { h, _ := os.Hostname(); return h }
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &Service{cfg: cfg, run: o.Runner, hc: o.HTTPClient, hostname: o.Hostname, now: o.Now, log: o.Log}, nil
}

// Config returns the effective configuration.
func (s *Service) Config() Config { return s.cfg }

// engine is implemented by the builtin and the restic engine.
type engine interface {
	Run(ctx context.Context, r *agentv1.RunBackup, progress ProgressFunc) (*agentv1.BackupRunResult, error)
	List(ctx context.Context, r *agentv1.ListBackupSnapshots) (*agentv1.BackupSnapshotList, error)
	Restore(ctx context.Context, r *agentv1.RestoreBackup, progress ProgressFunc) (*agentv1.BackupRestoreResult, error)
	RestoreTest(ctx context.Context, r *agentv1.BackupRestoreTest, progress ProgressFunc) (*agentv1.BackupRestoreTestResult, error)
	Prune(ctx context.Context, r *agentv1.PruneBackups) (*agentv1.BackupPruneResult, error)
}

// resticBinary returns the restic path or "" when restic is unavailable.
func (s *Service) resticBinary() string {
	p := s.cfg.ResticPath
	if p == "none" {
		return ""
	}
	if filepath.IsAbs(p) {
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p
		}
		return ""
	}
	if found, err := s.run.LookPath(p); err == nil {
		return found
	}
	return ""
}

var resticVersionRe = regexp.MustCompile(`restic (\d+)\.(\d+)\.(\d+)`)

func (s *Service) resticVersion(ctx context.Context, bin string) (string, [3]int) {
	out := newLimitedBuffer(4096)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := s.run.Run(ctx, Cmd{Path: bin, Args: []string{"version"}, Stdout: out, Stderr: out}); err != nil {
		return "", [3]int{}
	}
	m := resticVersionRe.FindStringSubmatch(out.String())
	if m == nil {
		return "", [3]int{}
	}
	var v [3]int
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]), v
}

// engineFor returns the engine of a repository.
func (s *Service) engineFor(ctx context.Context, repo *agentv1.BackupRepository) (engine, agentv1.BackupEngine, error) {
	switch repo.GetEngine() {
	case agentv1.BackupEngine_BACKUP_ENGINE_BUILTIN:
		b, err := s.builtin(repo)
		return b, agentv1.BackupEngine_BACKUP_ENGINE_BUILTIN, err
	case agentv1.BackupEngine_BACKUP_ENGINE_RESTIC:
		bin := s.resticBinary()
		if bin == "" {
			return nil, 0, errors.New("restic is not installed (agent.json backups.restic_path)")
		}
		r, err := s.restic(ctx, repo, bin)
		return r, agentv1.BackupEngine_BACKUP_ENGINE_RESTIC, err
	}
	if bin := s.resticBinary(); bin != "" {
		r, err := s.restic(ctx, repo, bin)
		return r, agentv1.BackupEngine_BACKUP_ENGINE_RESTIC, err
	}
	b, err := s.builtin(repo)
	return b, agentv1.BackupEngine_BACKUP_ENGINE_BUILTIN, err
}

// Detect reports the available engines and tools.
func (s *Service) Detect(ctx context.Context) (*agentv1.BackupEngineInfo, error) {
	info := &agentv1.BackupEngineInfo{
		AutoEngine:   agentv1.BackupEngine_BACKUP_ENGINE_BUILTIN,
		AllowedRoots: append([]string{}, s.cfg.AllowedRoots...),
		RestoreRoots: append([]string{}, s.cfg.RestoreRoots...),
	}
	if bin := s.resticBinary(); bin != "" {
		info.ResticAvailable = true
		info.ResticVersion, _ = s.resticVersion(ctx, bin)
		info.AutoEngine = agentv1.BackupEngine_BACKUP_ENGINE_RESTIC
	}
	if s.cfg.databasesAllowed() {
		for _, t := range []string{"pg_dump", "psql", "createdb", "dropdb", "mysqldump", "mysql", "mariadb-dump", "mariadb"} {
			if _, err := s.tool(t); err == nil {
				info.Tools = append(info.Tools, t)
			}
		}
	}
	return info, nil
}

// Run executes RunBackup.
func (s *Service) Run(ctx context.Context, r *agentv1.RunBackup, progress ProgressFunc) (*agentv1.BackupRunResult, error) {
	e, kind, err := s.engineFor(ctx, r.GetRepository())
	if err != nil {
		return nil, err
	}
	red := repoRedactor(r.GetRepository(), r.GetSources())
	res, err := e.Run(ctx, r, progress)
	if err != nil {
		return nil, red.Err(err)
	}
	res.Engine = kind
	for _, src := range res.GetSources() {
		src.Error = red.String(src.GetError())
	}
	for i, w := range res.Warnings {
		res.Warnings[i] = red.String(w)
	}
	return res, nil
}

// List executes ListBackupSnapshots.
func (s *Service) List(ctx context.Context, r *agentv1.ListBackupSnapshots) (*agentv1.BackupSnapshotList, error) {
	e, _, err := s.engineFor(ctx, r.GetRepository())
	if err != nil {
		return nil, err
	}
	res, err := e.List(ctx, r)
	return res, repoRedactor(r.GetRepository(), nil).Err(err)
}

// Restore executes RestoreBackup.
func (s *Service) Restore(ctx context.Context, r *agentv1.RestoreBackup, progress ProgressFunc) (*agentv1.BackupRestoreResult, error) {
	e, _, err := s.engineFor(ctx, r.GetRepository())
	if err != nil {
		return nil, err
	}
	red := repoRedactor(r.GetRepository(), nil)
	for _, d := range r.GetDatabases() {
		red.Add(d.GetTarget().GetPassword())
	}
	res, err := e.Restore(ctx, r, progress)
	return res, red.Err(err)
}

// RestoreTest executes BackupRestoreTest.
func (s *Service) RestoreTest(ctx context.Context, r *agentv1.BackupRestoreTest, progress ProgressFunc) (*agentv1.BackupRestoreTestResult, error) {
	e, _, err := s.engineFor(ctx, r.GetRepository())
	if err != nil {
		return nil, err
	}
	red := repoRedactor(r.GetRepository(), nil)
	for _, d := range r.GetDatabases() {
		red.Add(d.GetTarget().GetPassword())
	}
	started := s.now()
	res, err := e.RestoreTest(ctx, r, progress)
	if err != nil {
		return nil, red.Err(err)
	}
	for _, c := range res.GetChecks() {
		c.Message = red.String(c.GetMessage())
	}
	res.SnapshotId = r.GetSnapshotId()
	res.StartedAt, res.FinishedAt = ts(started), ts(s.now())
	return res, nil
}

// Prune executes PruneBackups.
func (s *Service) Prune(ctx context.Context, r *agentv1.PruneBackups) (*agentv1.BackupPruneResult, error) {
	e, _, err := s.engineFor(ctx, r.GetRepository())
	if err != nil {
		return nil, err
	}
	res, err := e.Prune(ctx, r)
	return res, repoRedactor(r.GetRepository(), nil).Err(err)
}

// repoRedactor collects every secret of an action.
func repoRedactor(repo *agentv1.BackupRepository, sources []*agentv1.BackupSource) *Redactor {
	red := NewRedactor(repo.GetS3().GetSecretAccessKey(), repo.GetS3().GetAccessKeyId())
	if k := repo.GetEncryption().GetKey(); len(k) > 0 {
		if pw, err := ResticPassword(k); err == nil {
			red.Add(pw)
		}
	}
	for _, src := range sources {
		red.Add(src.GetDatabase().GetPassword())
	}
	return red
}

// repoBase is the object key prefix of a job: "<prefix>/<job_id>".
func repoBase(repo *agentv1.BackupRepository) string {
	p := strings.Trim(repo.GetS3().GetPrefix(), "/")
	if p == "" {
		return repo.GetJobId()
	}
	return p + "/" + repo.GetJobId()
}
