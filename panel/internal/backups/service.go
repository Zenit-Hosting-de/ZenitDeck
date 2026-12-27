package backups

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

// DB is the database (a *pgxpool.Pool).
type DB interface {
	sqlc.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Sealer encrypts secrets at rest (*crypto.Sealer).
type Sealer interface {
	Seal(plaintext, aad []byte) ([]byte, error)
	Open(sealed, aad []byte) ([]byte, error)
}

// Enqueuer enqueues jobs (*jobs.Engine).
type Enqueuer interface {
	Enqueue(ctx context.Context, db sqlc.DBTX, kind string, payload any, o jobs.EnqueueOptions) (jobs.Record, error)
}

var _ Enqueuer = (*jobs.Engine)(nil)

// Publisher receives backup events for alerting (alerts.BackupEventSource).
// Implementations must not block.
type Publisher interface {
	Publish(serverID uuid.UUID, kind, message string, attrs map[string]string)
}

// Event kinds published on failures.
const (
	EventBackupFailed      = "backup_failed"
	EventRestoreTestFailed = "backup_restore_test_failed"
	EventRestoreFailed     = "backup_restore_failed"
)

// Actor is the user (or "system") requesting a change.
type Actor struct {
	Name     string
	ID       uuid.UUID
	IsAdmin  bool
	FreshMFA bool
}

func (a Actor) name() string {
	n := textutil.Clean(a.Name, 256)
	if n == "" {
		return "system"
	}
	return n
}

// Options are the dependencies of the Service.
type Options struct {
	DB        DB
	Sealer    Sealer
	Agent     Agent
	Queue     Enqueuer
	Publisher Publisher
	// Metrics records runs and scheduler ticks (nil: not recorded).
	Metrics *Metrics
	Now     func() time.Time
	Log     *slog.Logger
}

// Service manages targets, jobs and runs.
type Service struct {
	cfg    Config
	db     DB
	q      *sqlc.Queries
	sealer Sealer
	agent  Agent
	queue  Enqueuer
	pub    Publisher
	m      *Metrics
	now    func() time.Time
	log    *slog.Logger
}

// New creates the service. cfg must be validated.
func New(cfg Config, o Options) (*Service, error) {
	if o.DB == nil || o.Sealer == nil || o.Agent == nil || o.Queue == nil {
		return nil, errors.New("backups: DB, Sealer, Agent and Queue are required")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &Service{cfg: cfg, db: o.DB, q: sqlc.New(o.DB), sealer: o.Sealer, agent: o.Agent, queue: o.Queue,
		pub: o.Publisher, m: o.Metrics, now: o.Now, log: o.Log}, nil
}

// Config returns the configuration.
func (s *Service) Config() Config { return s.cfg }

func isUniqueViolation(err error) bool {
	type sqlState interface{ SQLState() string }
	var e sqlState
	return errors.As(err, &e) && e.SQLState() == "23505"
}

func notFound(err error, what string) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrNotFound, what)
	}
	return err
}

// AAD of the sealed columns (bound to table, column and row id).
func credsAAD(id uuid.UUID) []byte     { return []byte("backup_targets:creds_enc:" + id.String()) }
func keyAAD(id uuid.UUID) []byte       { return []byte("backup_jobs:key_enc:" + id.String()) }
func dbSecretsAAD(id uuid.UUID) []byte { return []byte("backup_jobs:db_secrets_enc:" + id.String()) }

type targetCreds struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
}

// ---------------------------------------------------------------- targets

// Target is a target without credentials.
type Target struct {
	sqlc.BackupTarget
	JobCount int32
}

// ListTargets returns all targets.
func (s *Service) ListTargets(ctx context.Context) ([]Target, error) {
	rows, err := s.q.ListBackupTargets(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Target, 0, len(rows))
	for _, r := range rows {
		out = append(out, Target{BackupTarget: sqlc.BackupTarget{ID: r.ID, Name: r.Name, Endpoint: r.Endpoint, Bucket: r.Bucket,
			Prefix: r.Prefix, Region: r.Region, PathStyle: r.PathStyle, AccessKeyHint: r.AccessKeyHint, Version: r.Version,
			CreatedBy: r.CreatedBy, UpdatedBy: r.UpdatedBy, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}, JobCount: r.JobCount})
	}
	return out, nil
}

// GetTarget returns one target.
func (s *Service) GetTarget(ctx context.Context, id uuid.UUID) (Target, error) {
	t, err := s.q.GetBackupTarget(ctx, id)
	if err != nil {
		return Target{}, notFound(err, "backup target")
	}
	n, err := s.q.CountBackupJobsForTarget(ctx, id)
	if err != nil {
		return Target{}, err
	}
	t.CredsEnc = nil
	return Target{BackupTarget: t, JobCount: n}, nil
}

func (s *Service) sealCreds(id uuid.UUID, in TargetInput) ([]byte, error) {
	b, err := json.Marshal(targetCreds{AccessKeyID: in.AccessKeyID, SecretAccessKey: in.SecretAccessKey})
	if err != nil {
		return nil, err
	}
	return s.sealer.Seal(b, credsAAD(id))
}

// CreateTarget creates a target (credentials required).
func (s *Service) CreateTarget(ctx context.Context, in TargetInput, a Actor) (Target, error) {
	if err := in.Validate(s.cfg.AllowHTTPEndpoints, true); err != nil {
		return Target{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Target{}, err
	}
	enc, err := s.sealCreds(id, in)
	if err != nil {
		return Target{}, fmt.Errorf("seal credentials: %w", err)
	}
	t, err := s.q.CreateBackupTarget(ctx, sqlc.CreateBackupTargetParams{ID: id, Name: in.Name, Endpoint: strings.TrimSuffix(in.Endpoint, "/"),
		Bucket: in.Bucket, Prefix: in.Prefix, Region: in.Region, PathStyle: in.PathStyle, AccessKeyHint: AccessKeyHint(in.AccessKeyID),
		CredsEnc: enc, CreatedBy: a.name()})
	if isUniqueViolation(err) {
		return Target{}, fmt.Errorf("%w: a backup target named %q exists", ErrConflict, in.Name)
	}
	if err != nil {
		return Target{}, err
	}
	t.CredsEnc = nil
	return Target{BackupTarget: t}, nil
}

// UpdateTarget updates a target; empty credentials keep the stored ones.
func (s *Service) UpdateTarget(ctx context.Context, id uuid.UUID, version int32, in TargetInput, a Actor) (Target, error) {
	if err := in.Validate(s.cfg.AllowHTTPEndpoints, false); err != nil {
		return Target{}, err
	}
	cur, err := s.q.GetBackupTarget(ctx, id)
	if err != nil {
		return Target{}, notFound(err, "backup target")
	}
	enc, hint := cur.CredsEnc, cur.AccessKeyHint
	if in.AccessKeyID != "" {
		if enc, err = s.sealCreds(id, in); err != nil {
			return Target{}, fmt.Errorf("seal credentials: %w", err)
		}
		hint = AccessKeyHint(in.AccessKeyID)
	}
	t, err := s.q.UpdateBackupTarget(ctx, sqlc.UpdateBackupTargetParams{ID: id, Version: version, Name: in.Name,
		Endpoint: strings.TrimSuffix(in.Endpoint, "/"), Bucket: in.Bucket, Prefix: in.Prefix, Region: in.Region, PathStyle: in.PathStyle,
		AccessKeyHint: hint, CredsEnc: enc, UpdatedBy: a.name()})
	switch {
	case isUniqueViolation(err):
		return Target{}, fmt.Errorf("%w: a backup target named %q exists", ErrConflict, in.Name)
	case errors.Is(err, pgx.ErrNoRows):
		return Target{}, fmt.Errorf("%w: the target was changed concurrently (version %d is outdated)", ErrConflict, version)
	case err != nil:
		return Target{}, err
	}
	n, _ := s.q.CountBackupJobsForTarget(ctx, id)
	t.CredsEnc = nil
	return Target{BackupTarget: t, JobCount: n}, nil
}

// DeleteTarget deletes an unused target.
func (s *Service) DeleteTarget(ctx context.Context, id uuid.UUID) error {
	n, err := s.q.CountBackupJobsForTarget(ctx, id)
	if err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%w: %d backup job(s) use the target", ErrInUse, n)
	}
	rows, err := s.q.DeleteBackupTarget(ctx, id)
	if err != nil {
		type sqlState interface{ SQLState() string }
		var e sqlState
		if errors.As(err, &e) && e.SQLState() == "23503" {
			return fmt.Errorf("%w: backup jobs use the target", ErrInUse)
		}
		return err
	}
	if rows == 0 {
		return fmt.Errorf("%w: backup target", ErrNotFound)
	}
	return nil
}

func (s *Service) targetCreds(t sqlc.BackupTarget) (targetCreds, error) {
	var c targetCreds
	b, err := s.sealer.Open(t.CredsEnc, credsAAD(t.ID))
	if err != nil {
		return c, fmt.Errorf("open credentials of target %s: %w", t.Name, err)
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("decode credentials of target %s: %w", t.Name, err)
	}
	return c, nil
}

// ------------------------------------------------------------------- jobs

// JobInput creates or updates a job. Database source passwords left empty
// on update keep the stored password of the source with the same label.
type JobInput struct {
	Name                string
	Description         string
	Enabled             bool
	TargetID            uuid.UUID
	ServerID            uuid.UUID
	ClusterID           uuid.UUID
	ClusterRole         string
	Sources             []Source
	Engine              string
	Schedule            string
	Timezone            string
	Retention           Retention
	RestoreTestEnabled  bool
	RestoreTestSchedule string
}

// Job is a job with decoded sources (without passwords).
type Job struct {
	sqlc.BackupJob
	TargetName  string
	ServerName  string
	ClusterName string
	SourceList  []Source
	// PasswordSet lists the source labels with a stored password.
	PasswordSet     map[string]bool
	RetentionPolicy Retention
	LastRun         *sqlc.BackupRun
	LastRestoreTest *sqlc.BackupRun
}

// Validate checks the input against the configuration.
func (s *Service) validateJob(in *JobInput, now time.Time) error {
	if !ValidName(in.Name) {
		return invalidf("name must match %s", nameRe)
	}
	if len(in.Description) > 1000 || hasControl(strings.ReplaceAll(in.Description, "\n", " ")) {
		return invalidf("description too long or contains control characters")
	}
	if in.TargetID == uuid.Nil {
		return invalidf("target is required")
	}
	if (in.ServerID == uuid.Nil) == (in.ClusterID == uuid.Nil) {
		return invalidf("exactly one of server or logical cluster is required")
	}
	if in.ServerID != uuid.Nil && in.ClusterRole != "" {
		return invalidf("cluster_role is only valid for cluster jobs")
	}
	if !ValidRole(in.ClusterRole) {
		return invalidf("invalid cluster role")
	}
	if err := ValidateSources(in.Sources, s.cfg.MaxSources, s.cfg.MaxPatterns); err != nil {
		return err
	}
	if in.Engine == "" {
		in.Engine = EngineAuto
	}
	if !ValidEngine(in.Engine) {
		return invalidf("engine must be auto, restic or builtin")
	}
	if in.Timezone == "" {
		in.Timezone = s.cfg.DefaultTimezone
	}
	loc, err := time.LoadLocation(in.Timezone)
	if err != nil || len(in.Timezone) > 64 {
		return invalidf("unknown timezone %q", in.Timezone)
	}
	for _, sc := range []struct{ name, expr string }{{"schedule", in.Schedule}, {"restore_test_schedule", in.RestoreTestSchedule}} {
		if sc.expr == "" {
			continue
		}
		p, err := ParseSchedule(sc.expr)
		if err != nil {
			return invalidf("%s: %v", sc.name, err)
		}
		if p.Next(now, loc).IsZero() {
			return invalidf("%s never fires", sc.name)
		}
		if d := p.MinInterval(now, loc); d > 0 && d < s.cfg.MinScheduleInterval.Duration {
			return invalidf("%s fires every %s; the minimum interval is %s", sc.name, d, s.cfg.MinScheduleInterval.Duration)
		}
	}
	return ValidateRetention(in.Retention)
}

func nextFire(expr, tz string, now time.Time) *time.Time {
	if expr == "" {
		return nil
	}
	p, err := ParseSchedule(expr)
	if err != nil {
		return nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil
	}
	n := p.Next(now, loc)
	if n.IsZero() {
		return nil
	}
	n = n.UTC()
	return &n
}

func nullUUID(id uuid.UUID) uuid.NullUUID { return uuid.NullUUID{UUID: id, Valid: id != uuid.Nil} }

// splitSources returns the JSON of the sources (without passwords) and the
// passwords by label.
func splitSources(src []Source) ([]byte, map[string]string, error) {
	pw := map[string]string{}
	clean := make([]Source, len(src))
	for i, s := range src {
		clean[i] = s
		if s.Database != nil {
			d := *s.Database
			if d.Password != "" {
				pw[s.Label] = d.Password
			}
			d.Password = ""
			clean[i].Database = &d
		}
	}
	b, err := json.Marshal(clean)
	return b, pw, err
}

// jobScope is where a job runs (the servers its database sources connect
// from).
type jobScope struct {
	ServerID    uuid.NullUUID
	ClusterID   uuid.NullUUID
	ClusterRole string
}

// keepStoredPasswords copies the stored password of a database source into
// pw when the update leaves it empty. A stored password is only kept while
// the connection identity is unchanged (same kind, database name, host, port
// and user, and the job runs on the same server or cluster role); otherwise
// the stored password could be sent to a host or database the caller chose
// (pg_dump/mysqldump would authenticate there), so the password must be
// entered again.
func keepStoredPasswords(pw, stored map[string]string, oldSources []Source, oldScope jobScope, newSources []Source, newScope jobScope) error {
	prev := make(map[string]*DatabaseSource, len(oldSources))
	for _, src := range oldSources {
		if src.Database != nil {
			prev[src.Label] = src.Database
		}
	}
	for _, src := range newSources {
		if src.Database == nil || pw[src.Label] != "" || stored[src.Label] == "" {
			continue
		}
		o, ok := prev[src.Label]
		d := src.Database
		if !ok || o.Kind != d.Kind || o.Name != d.Name || o.Host != d.Host || o.Port != d.Port || o.Username != d.Username || oldScope != newScope {
			return invalidf("source %q: the connection (kind, name, host, port, user, server or cluster) changed: enter the database password again", src.Label)
		}
		pw[src.Label] = stored[src.Label]
	}
	return nil
}

// requiresAdminUpdate reports whether updating cur to in mutates fields that
// could redirect an active restore or repoint stored database credentials.
func requiresAdminUpdate(cur sqlc.BackupJob, curSources []Source, stored map[string]string, in JobInput, pw map[string]string, activeRestores int) (bool, string) {
	targetChanged := cur.TargetID != in.TargetID
	scopeChanged := cur.ServerID != nullUUID(in.ServerID) || cur.ClusterID != nullUUID(in.ClusterID) || cur.ClusterRole != in.ClusterRole
	oldDB := map[string]DatabaseSource{}
	for _, src := range curSources {
		if src.Database != nil {
			d := *src.Database
			d.Password = ""
			oldDB[src.Label] = d
		}
	}
	newDB := map[string]DatabaseSource{}
	for _, src := range in.Sources {
		if src.Database != nil {
			d := *src.Database
			d.Password = ""
			newDB[src.Label] = d
		}
	}
	existingDBChanged := false
	for label, o := range oldDB {
		if n, ok := newDB[label]; !ok || o != n {
			existingDBChanged = true
			break
		}
	}
	for label := range stored {
		n, ok := newDB[label]
		if !ok {
			continue
		}
		if o, wasDB := oldDB[label]; !wasDB || o != n {
			existingDBChanged = true
			break
		}
	}
	anyDBChanged := existingDBChanged || len(oldDB) != len(newDB)
	if activeRestores > 0 && (targetChanged || scopeChanged || anyDBChanged || len(pw) > 0) {
		return true, "changing target, server/cluster scope, or database settings while a restore is queued or running requires the admin role and a fresh second factor"
	}
	if len(stored) > 0 && (targetChanged || scopeChanged || existingDBChanged) {
		return true, "changing target, server/cluster scope, or database connection on a job with stored database credentials requires the admin role and a fresh second factor"
	}
	return false, ""
}

func (s *Service) sealSecrets(id uuid.UUID, pw map[string]string) ([]byte, error) {
	if len(pw) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(pw)
	if err != nil {
		return nil, err
	}
	return s.sealer.Seal(b, dbSecretsAAD(id))
}

func (s *Service) openSecrets(j sqlc.BackupJob) (map[string]string, error) {
	pw := map[string]string{}
	if len(j.DbSecretsEnc) == 0 {
		return pw, nil
	}
	b, err := s.sealer.Open(j.DbSecretsEnc, dbSecretsAAD(j.ID))
	if err != nil {
		return nil, fmt.Errorf("open database secrets of job %s: %w", j.Name, err)
	}
	if err := json.Unmarshal(b, &pw); err != nil {
		return nil, fmt.Errorf("decode database secrets of job %s: %w", j.Name, err)
	}
	return pw, nil
}

func (s *Service) jobKey(j sqlc.BackupJob) ([]byte, error) {
	k, err := s.sealer.Open(j.KeyEnc, keyAAD(j.ID))
	if err != nil {
		return nil, fmt.Errorf("open encryption key of job %s: %w", j.Name, err)
	}
	if len(k) != 32 {
		return nil, fmt.Errorf("encryption key of job %s has %d bytes", j.Name, len(k))
	}
	return k, nil
}

func (s *Service) checkTarget(ctx context.Context, q *sqlc.Queries, in JobInput) error {
	if _, err := q.GetBackupTarget(ctx, in.TargetID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return invalidf("unknown backup target")
		}
		return err
	}
	return nil
}

func mapJobErr(err error, name string) error {
	if isUniqueViolation(err) {
		return fmt.Errorf("%w: a backup job named %q exists", ErrConflict, name)
	}
	type sqlState interface{ SQLState() string }
	var e sqlState
	if errors.As(err, &e) && e.SQLState() == "23503" {
		return invalidf("unknown server, logical cluster or target")
	}
	return err
}

// CreateJob creates a job with a new random encryption key.
func (s *Service) CreateJob(ctx context.Context, in JobInput, a Actor) (Job, error) {
	now := s.now()
	if err := s.validateJob(&in, now); err != nil {
		return Job{}, err
	}
	if err := s.checkTarget(ctx, s.q, in); err != nil {
		return Job{}, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return Job{}, err
	}
	srcJSON, pw, err := splitSources(in.Sources)
	if err != nil {
		return Job{}, err
	}
	secrets, err := s.sealSecrets(id, pw)
	if err != nil {
		return Job{}, fmt.Errorf("seal database secrets: %w", err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return Job{}, err
	}
	keyEnc, err := s.sealer.Seal(key, keyAAD(id))
	if err != nil {
		return Job{}, fmt.Errorf("seal encryption key: %w", err)
	}
	ret, _ := json.Marshal(in.Retention)
	p := sqlc.CreateBackupJobParams{ID: id, Name: in.Name, Description: in.Description, Enabled: in.Enabled, TargetID: in.TargetID,
		ServerID: nullUUID(in.ServerID), ClusterID: nullUUID(in.ClusterID), ClusterRole: in.ClusterRole, Sources: srcJSON,
		DbSecretsEnc: secrets, KeyEnc: keyEnc, Engine: in.Engine, Schedule: in.Schedule, Timezone: in.Timezone, Retention: ret,
		RestoreTestEnabled: in.RestoreTestEnabled, RestoreTestSchedule: in.RestoreTestSchedule, CreatedBy: a.name()}
	if in.Enabled {
		p.NextRunAt = nextFire(in.Schedule, in.Timezone, now)
		if in.RestoreTestEnabled {
			p.NextRestoreTestAt = nextFire(in.RestoreTestSchedule, in.Timezone, now)
		}
	}
	row, err := s.q.CreateBackupJob(ctx, p)
	if err != nil {
		return Job{}, mapJobErr(err, in.Name)
	}
	return s.GetJob(ctx, row.ID)
}

// UpdateJob updates a job (optimistic locking with version).
func (s *Service) UpdateJob(ctx context.Context, id uuid.UUID, version int32, in JobInput, a Actor) (Job, error) {
	now := s.now()
	if err := s.validateJob(&in, now); err != nil {
		return Job{}, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Job{}, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := s.q.WithTx(tx)
	cur, err := q.GetBackupJobForUpdate(ctx, id)
	if err != nil {
		return Job{}, notFound(err, "backup job")
	}
	if cur.Version != version {
		return Job{}, fmt.Errorf("%w: the job was changed concurrently (version %d is outdated)", ErrConflict, version)
	}
	old, err := s.openSecrets(cur)
	if err != nil {
		return Job{}, err
	}
	srcJSON, pw, err := splitSources(in.Sources)
	if err != nil {
		return Job{}, err
	}
	var curSources []Source
	if err := json.Unmarshal(cur.Sources, &curSources); err != nil {
		return Job{}, fmt.Errorf("decode sources of job %s: %w", cur.Name, err)
	}
	var activeRestores int
	if err := tx.QueryRow(ctx, `SELECT count(*)::int FROM backup_runs WHERE job_id = $1 AND kind = $2 AND status IN ($3, $4)`,
		id, RunRestore, StatusQueued, StatusRunning).Scan(&activeRestores); err != nil {
		return Job{}, err
	}
	if needAdmin, reason := requiresAdminUpdate(cur, curSources, old, in, pw, activeRestores); needAdmin {
		if !a.IsAdmin {
			return Job{}, fmt.Errorf("%w: %s", ErrForbidden, reason)
		}
		if !a.FreshMFA {
			return Job{}, fmt.Errorf("%w: %s", ErrForbidden, auth.FreshMFAMessage)
		}
	}
	if err := s.checkTarget(ctx, q, in); err != nil {
		return Job{}, err
	}
	if err := keepStoredPasswords(pw, old, curSources, jobScope{cur.ServerID, cur.ClusterID, cur.ClusterRole},
		in.Sources, jobScope{nullUUID(in.ServerID), nullUUID(in.ClusterID), in.ClusterRole}); err != nil {
		return Job{}, err
	}
	secrets, err := s.sealSecrets(id, pw)
	if err != nil {
		return Job{}, fmt.Errorf("seal database secrets: %w", err)
	}
	ret, _ := json.Marshal(in.Retention)
	p := sqlc.UpdateBackupJobParams{ID: id, Version: version, Name: in.Name, Description: in.Description, Enabled: in.Enabled,
		TargetID: in.TargetID, ServerID: nullUUID(in.ServerID), ClusterID: nullUUID(in.ClusterID), ClusterRole: in.ClusterRole,
		Sources: srcJSON, DbSecretsEnc: secrets, Engine: in.Engine, Schedule: in.Schedule, Timezone: in.Timezone, Retention: ret,
		RestoreTestEnabled: in.RestoreTestEnabled, RestoreTestSchedule: in.RestoreTestSchedule, UpdatedBy: a.name()}
	if in.Enabled {
		p.NextRunAt = nextFire(in.Schedule, in.Timezone, now)
		if in.RestoreTestEnabled {
			p.NextRestoreTestAt = nextFire(in.RestoreTestSchedule, in.Timezone, now)
		}
	}
	if _, err := q.UpdateBackupJob(ctx, p); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Job{}, fmt.Errorf("%w: the job was changed concurrently", ErrConflict)
		}
		return Job{}, mapJobErr(err, in.Name)
	}
	if err := tx.Commit(ctx); err != nil {
		return Job{}, err
	}
	return s.GetJob(ctx, id)
}

// DeleteJob deletes a job with its run history. Snapshots in the bucket are
// kept (they stay readable only with the job key, which is deleted).
func (s *Service) DeleteJob(ctx context.Context, id uuid.UUID) error {
	n, err := s.q.DeleteBackupJob(ctx, id)
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: backup job", ErrNotFound)
	}
	return nil
}

func decodeJob(row sqlc.BackupJob, secrets map[string]string) (Job, error) {
	j := Job{BackupJob: row, PasswordSet: map[string]bool{}}
	if err := json.Unmarshal(row.Sources, &j.SourceList); err != nil {
		return Job{}, fmt.Errorf("decode sources of job %s: %w", row.Name, err)
	}
	if len(row.Retention) > 0 {
		if err := json.Unmarshal(row.Retention, &j.RetentionPolicy); err != nil {
			return Job{}, fmt.Errorf("decode retention of job %s: %w", row.Name, err)
		}
	}
	for l := range secrets {
		j.PasswordSet[l] = true
	}
	j.KeyEnc, j.DbSecretsEnc = nil, nil
	return j, nil
}

// GetJob returns a job (sealed columns are cleared).
func (s *Service) GetJob(ctx context.Context, id uuid.UUID) (Job, error) {
	row, err := s.q.GetBackupJob(ctx, id)
	if err != nil {
		return Job{}, notFound(err, "backup job")
	}
	sec, err := s.openSecrets(row)
	if err != nil {
		return Job{}, err
	}
	j, err := decodeJob(row, sec)
	if err != nil {
		return Job{}, err
	}
	all, err := s.q.ListBackupJobs(ctx, sqlc.ListBackupJobsParams{})
	if err == nil {
		for _, r := range all {
			if r.ID == id {
				j.TargetName, j.ServerName, j.ClusterName = r.TargetName, r.ServerName, r.ClusterName
			}
		}
	}
	latest, err := s.q.LatestBackupRuns(ctx)
	if err != nil {
		return Job{}, err
	}
	attachLatest(map[uuid.UUID]*Job{id: &j}, latest)
	return j, nil
}

func attachLatest(jobsByID map[uuid.UUID]*Job, runs []sqlc.BackupRun) {
	for i := range runs {
		r := runs[i]
		j := jobsByID[r.JobID]
		if j == nil {
			continue
		}
		switch r.Kind {
		case RunBackup:
			j.LastRun = &r
		case RunRestoreTest:
			j.LastRestoreTest = &r
		}
	}
}

// ListJobs lists jobs, optionally of one server (including cluster jobs of
// clusters the server belongs to) or one logical cluster.
func (s *Service) ListJobs(ctx context.Context, serverID, clusterID uuid.UUID) ([]Job, error) {
	rows, err := s.q.ListBackupJobs(ctx, sqlc.ListBackupJobsParams{ServerID: nullUUID(serverID), ClusterID: nullUUID(clusterID)})
	if err != nil {
		return nil, err
	}
	out := make([]Job, 0, len(rows))
	for _, r := range rows {
		row := sqlc.BackupJob{ID: r.ID, Name: r.Name, Description: r.Description, Enabled: r.Enabled, TargetID: r.TargetID,
			ServerID: r.ServerID, ClusterID: r.ClusterID, ClusterRole: r.ClusterRole, Sources: r.Sources, DbSecretsEnc: r.DbSecretsEnc,
			KeyEnc: r.KeyEnc, Engine: r.Engine, Schedule: r.Schedule, Timezone: r.Timezone, Retention: r.Retention,
			RestoreTestEnabled: r.RestoreTestEnabled, RestoreTestSchedule: r.RestoreTestSchedule, NextRunAt: r.NextRunAt,
			NextRestoreTestAt: r.NextRestoreTestAt, Version: r.Version, CreatedBy: r.CreatedBy, UpdatedBy: r.UpdatedBy,
			CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
		sec, err := s.openSecrets(row)
		if err != nil {
			return nil, err
		}
		j, err := decodeJob(row, sec)
		if err != nil {
			return nil, err
		}
		j.TargetName, j.ServerName, j.ClusterName = r.TargetName, r.ServerName, r.ClusterName
		out = append(out, j)
	}
	byID := map[uuid.UUID]*Job{}
	for i := range out {
		byID[out[i].ID] = &out[i]
	}
	latest, err := s.q.LatestBackupRuns(ctx)
	if err != nil {
		return nil, err
	}
	attachLatest(byID, latest)
	return out, nil
}

// jobServer is a server a job runs on.
type jobServer struct {
	ID   uuid.UUID
	Name string
}

func (s *Service) jobServers(ctx context.Context, q *sqlc.Queries, j sqlc.BackupJob) ([]jobServer, error) {
	if j.ServerID.Valid {
		srv, err := q.GetServer(ctx, j.ServerID.UUID)
		if err != nil {
			return nil, notFound(err, "server")
		}
		return []jobServer{{ID: srv.ID, Name: srv.Name}}, nil
	}
	rows, err := q.ListBackupClusterServers(ctx, sqlc.ListBackupClusterServersParams{ClusterID: j.ClusterID.UUID, Column2: j.ClusterRole})
	if err != nil {
		return nil, err
	}
	if len(rows) > s.cfg.MaxServersPerJob {
		rows = rows[:s.cfg.MaxServersPerJob]
	}
	out := make([]jobServer, 0, len(rows))
	for _, r := range rows {
		out = append(out, jobServer{ID: r.ID, Name: r.Name})
	}
	return out, nil
}

// RepoID is the repository id of a job on a server (also the agent job id).
func RepoID(jobID, serverID uuid.UUID) uuid.UUID { return uuid.NewSHA1(jobID, serverID[:]) }

// sortedLabels returns the map keys sorted (deterministic output).
func sortedLabels(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
