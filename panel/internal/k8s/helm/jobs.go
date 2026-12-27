package helm

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// Job kinds.
const (
	KindIndexRefresh = "helm.index_refresh"
	KindInstall      = "helm.install"
	KindUpgrade      = "helm.upgrade"
	KindRollback     = "helm.rollback"
	KindUninstall    = "helm.uninstall"
)

// Audit actions of job outcomes (actor "system", requesting user in the
// details). The API audits the requests themselves.
const (
	ActionInstallFinished   = "helm.release.install.finished"
	ActionUpgradeFinished   = "helm.release.upgrade.finished"
	ActionRollbackFinished  = "helm.release.rollback.finished"
	ActionUninstallFinished = "helm.release.uninstall.finished"
	TargetRelease           = "helm_release"
	TargetRepository        = "helm_repository"
)

// Errors returned when a queued Helm operation's acting user can no longer
// execute the operation.
var (
	ErrActorDisabled    = errors.New("the acting user no longer exists or is disabled")
	ErrActorRoleRevoked = errors.New("the acting user no longer has the required role")
)

// UserResolver returns the current username and role of a ZenitDeck user so
// async jobs never impersonate a deleted, disabled, or downgraded account.
type UserResolver interface {
	ResolveActor(ctx context.Context, userID uuid.NullUUID, username string) (User, error)
}

type dbUserResolver struct {
	db  sqlc.DBTX
	now func() time.Time
}

func (d dbUserResolver) isUnavailable(u sqlc.User) bool {
	if u.Disabled {
		return true
	}
	now := time.Now()
	if d.now != nil {
		now = d.now()
	}
	return u.LockedUntil != nil && u.LockedUntil.After(now)
}

func (d dbUserResolver) ResolveActor(ctx context.Context, userID uuid.NullUUID, username string) (User, error) {
	q := sqlc.New(d.db)
	var (
		u   sqlc.User
		err error
	)
	if userID.Valid {
		u, err = q.GetUser(ctx, userID.UUID)
	} else {
		if username == "" {
			return User{}, ErrActorDisabled
		}
		u, err = q.GetUserByUsername(ctx, username)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrActorDisabled
	}
	if err != nil {
		return User{}, err
	}
	if d.isUnavailable(u) {
		return User{}, ErrActorDisabled
	}
	return User{Name: u.Username, Role: u.Role}, nil
}

func (s *Service) resolveActor(ctx context.Context, userID uuid.NullUUID, username string) (User, error) {
	resolver := s.users
	if resolver == nil {
		if s.db == nil {
			return User{}, errors.New("helm: no user resolver configured")
		}
		resolver = dbUserResolver{db: s.db}
	}
	u, err := resolver.ResolveActor(ctx, userID, username)
	if err != nil {
		return User{}, fmt.Errorf("actor %s: %w", username, err)
	}
	role, err := auth.ParseRole(u.Role)
	if err != nil || role < auth.RoleOperator {
		return User{}, fmt.Errorf("actor %s: %w", u.Name, ErrActorRoleRevoked)
	}
	return User{Name: u.Name, Role: role.String()}, nil
}

// Engine is the part of *jobs.Engine used here.
type Engine interface {
	Register(kind string, h jobs.HandlerFunc, o jobs.KindOptions) error
	Enqueue(ctx context.Context, db sqlc.DBTX, kind string, payload any, o jobs.EnqueueOptions) (jobs.Record, error)
}

var _ Engine = (*jobs.Engine)(nil)

// RefreshPayload is the payload of KindIndexRefresh (Nil: all repositories).
type RefreshPayload struct {
	RepositoryID uuid.UUID `json:"repository_id,omitzero"`
}

// OpPayload is the payload of the release jobs. It holds no secrets: values
// are in helm_operation_values (encrypted), keyed by the job id.
type OpPayload struct {
	Op     Op     `json:"op"`
	Target Target `json:"target"`
	User   User   `json:"user"`
	// Install/upgrade.
	Chart           *ChartRef `json:"chart,omitempty"`
	PlanDigest      string    `json:"plan_digest,omitempty"`
	ValuesSHA256    string    `json:"values_sha256,omitempty"`
	CreateNamespace bool      `json:"create_namespace,omitempty"`
	// Rollback.
	Revision int `json:"revision,omitempty"`
	// Uninstall.
	KeepHistory bool `json:"keep_history,omitempty"`
	// Options.
	Wait           bool `json:"wait,omitempty"`
	Atomic         bool `json:"atomic,omitempty"`
	TimeoutSeconds int  `json:"timeout_seconds,omitempty"`
}

func (p OpPayload) kind() (string, error) {
	switch p.Op {
	case OpInstall:
		return KindInstall, nil
	case OpUpgrade:
		return KindUpgrade, nil
	case OpRollback:
		return KindRollback, nil
	case OpUninstall:
		return KindUninstall, nil
	}
	return "", invalidf("unknown operation %q", p.Op)
}

// DedupeKey allows one running operation per release.
func (t Target) DedupeKey() string {
	return "helm:" + t.ClusterID.String() + ":" + t.Namespace + ":" + t.Release
}

// AuditTarget is the audit target id of a release.
func (t Target) AuditTarget() string {
	return t.ClusterID.String() + "/" + t.Namespace + "/" + t.Release
}

// EnqueueOperation enqueues a release job in the caller's transaction and,
// for install/upgrade, stores the values encrypted for it.
func (s *Service) EnqueueOperation(ctx context.Context, tx sqlc.DBTX, e Engine, p OpPayload, vals *Values, o jobs.EnqueueOptions) (jobs.Record, error) {
	kind, err := p.kind()
	if err != nil {
		return jobs.Record{}, err
	}
	if err := p.Target.Validate(); err != nil {
		return jobs.Record{}, err
	}
	if (p.Op == OpInstall || p.Op == OpUpgrade) && (vals == nil || p.Chart == nil || p.PlanDigest == "") {
		return jobs.Record{}, invalidf("install and upgrade need chart, values and plan digest")
	}
	if o.ID == uuid.Nil {
		if o.ID, err = uuid.NewV7(); err != nil {
			return jobs.Record{}, err
		}
	}
	o.DedupeKey = p.Target.DedupeKey()
	o.TargetKind, o.TargetID = TargetRelease, p.Target.AuditTarget()
	if vals != nil {
		p.ValuesSHA256 = vals.SHA256
	}
	rec, err := e.Enqueue(ctx, tx, kind, p, o)
	if err != nil {
		return jobs.Record{}, err
	}
	if vals != nil {
		enc, err := s.sealer.Seal(vals.Raw, valuesAAD(rec.ID))
		if err != nil {
			return jobs.Record{}, err
		}
		if err := sqlc.New(tx).InsertHelmOperationValues(ctx, sqlc.InsertHelmOperationValuesParams{JobID: rec.ID, ValuesEnc: enc}); err != nil {
			return jobs.Record{}, err
		}
	}
	return rec, nil
}

// EnqueueRefresh enqueues an index refresh (repoID Nil: all repositories).
func (s *Service) EnqueueRefresh(ctx context.Context, db sqlc.DBTX, e Engine, repoID uuid.UUID, o jobs.EnqueueOptions) (jobs.Record, error) {
	o.DedupeKey = KindIndexRefresh
	if repoID != uuid.Nil {
		o.DedupeKey += ":" + repoID.String()
		o.TargetKind, o.TargetID = TargetRepository, repoID.String()
	}
	return e.Enqueue(ctx, db, KindIndexRefresh, RefreshPayload{RepositoryID: repoID}, o)
}

// RegisterJobs registers the job kinds (before the engine runs).
func (s *Service) RegisterJobs(e Engine) error {
	if err := e.Register(KindIndexRefresh, s.runRefresh, jobs.KindOptions{
		MaxAttempts: 3, Timeout: 10 * time.Minute, OnLeaseExpiry: jobs.LeaseRequeue}); err != nil {
		return err
	}
	// Apply jobs are not idempotent: an interrupted one fails with "outcome
	// unknown" instead of running again.
	opts := jobs.KindOptions{MaxAttempts: 1, Timeout: s.cfg.MaxTimeout.Duration + s.cfg.PlanTimeout.Duration + 5*time.Minute,
		OnLeaseExpiry: jobs.LeaseFail}
	for _, k := range []string{KindInstall, KindUpgrade, KindRollback, KindUninstall} {
		if err := e.Register(k, s.runOperation, opts); err != nil {
			return err
		}
	}
	return nil
}

// RefreshResult is the result of KindIndexRefresh.
type RefreshResult struct {
	Charts   int `json:"charts,omitempty"`
	Versions int `json:"versions,omitempty"`
}

func (s *Service) runRefresh(ctx context.Context, j *jobs.Job) (any, error) {
	var p RefreshPayload
	if err := j.Decode(&p); err != nil {
		return nil, err
	}
	if p.RepositoryID == uuid.Nil {
		j.Progress("refreshing all repository indexes", -1)
		return nil, s.RefreshAll(ctx)
	}
	j.Progress("downloading index", 10)
	c, v, err := s.RefreshIndex(ctx, p.RepositoryID)
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalid) || errors.Is(err, ErrTooLarge) {
			return nil, err
		}
		return nil, jobs.Retryable(err)
	}
	j.Progress(fmt.Sprintf("index stored: %d charts, %d versions", c, v), 100)
	return RefreshResult{Charts: c, Versions: v}, nil
}

// OpResult is the result of the release jobs.
type OpResult struct {
	Revision int    `json:"revision,omitempty"`
	Status   string `json:"status,omitempty"`
	Info     string `json:"info,omitempty"`
}

// maxHelmLogLines bounds Helm's debug output copied into a job.
const maxHelmLogLines = 500

func (s *Service) runOperation(ctx context.Context, j *jobs.Job) (res any, err error) {
	var p OpPayload
	if err := j.Decode(&p); err != nil {
		return nil, err
	}
	action, ok := map[Op]string{OpInstall: ActionInstallFinished, OpUpgrade: ActionUpgradeFinished,
		OpRollback: ActionRollbackFinished, OpUninstall: ActionUninstallFinished}[p.Op]
	if !ok {
		return nil, invalidf("unknown operation %q", p.Op)
	}
	details := map[string]any{"job_id": j.ID.String(), "requested_by": p.User.Name, "cluster_id": p.Target.ClusterID.String(),
		"namespace": p.Target.Namespace, "release": p.Target.Release}
	defer func() {
		if p.Op == OpInstall || p.Op == OpUpgrade {
			// The values are only needed by this attempt (max_attempts 1).
			dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if derr := s.q().DeleteHelmOperationValues(dctx, j.ID); derr != nil {
				s.log.Error("delete helm job values", "job", j.ID, "err", derr)
			}
			cancel()
		}
		if r, ok := res.(OpResult); ok && r.Revision > 0 {
			details["revision"] = r.Revision
		}
		s.auditJob(ctx, action, p.Target, details, err)
	}()
	actor, err := s.resolveActor(ctx, j.CreatedByID, p.User.Name)
	if err != nil {
		return nil, err
	}
	details["requested_by"] = actor.Name
	details["actor_role"] = actor.Role
	var lines atomic.Int32
	log := func(format string, args ...any) {
		if n := lines.Add(1); n <= maxHelmLogLines {
			j.Logf(format, args...)
		} else if n == maxHelmLogLines+1 {
			j.Log("further Helm output suppressed")
		}
	}
	opts, err := ApplyOptions{Wait: p.Wait, Atomic: p.Atomic, Timeout: time.Duration(p.TimeoutSeconds) * time.Second}.Normalize(s.cfg)
	if err != nil {
		return nil, err
	}
	switch p.Op {
	case OpInstall, OpUpgrade:
		if p.Chart == nil {
			return nil, invalidf("payload without chart")
		}
		details["chart"], details["version"] = p.Chart.Chart, p.Chart.Version
		details["values_sha256"] = p.ValuesSHA256
		j.Progress("loading values", 5)
		vals, err := s.jobValues(ctx, j.ID, p.ValuesSHA256)
		if err != nil {
			return nil, err
		}
		j.Progress(fmt.Sprintf("loading chart %s %s", p.Chart.Chart, p.Chart.Version), 10)
		lc, err := s.LoadChart(ctx, *p.Chart)
		if err != nil {
			return nil, err
		}
		if p.Op == OpInstall {
			j.Progress(fmt.Sprintf("installing %s into %s", p.Target.Release, p.Target.Namespace), 30)
			rel, err := s.Releases.Install(ctx, InstallRequest{Target: p.Target, CreateNamespace: p.CreateNamespace}, lc, vals, actor,
				p.PlanDigest, opts, log)
			if err != nil {
				return nil, err
			}
			j.Progress(fmt.Sprintf("installed revision %d (%s)", rel.Version, rel.Info.Status), 100)
			return OpResult{Revision: rel.Version, Status: rel.Info.Status.String()}, nil
		}
		j.Progress(fmt.Sprintf("upgrading %s in %s", p.Target.Release, p.Target.Namespace), 30)
		rel, err := s.Releases.Upgrade(ctx, UpgradeRequest{Target: p.Target}, lc, vals, actor, p.PlanDigest, opts, log)
		if err != nil {
			return nil, err
		}
		j.Progress(fmt.Sprintf("upgraded to revision %d (%s)", rel.Version, rel.Info.Status), 100)
		return OpResult{Revision: rel.Version, Status: rel.Info.Status.String()}, nil
	case OpRollback:
		details["to_revision"] = p.Revision
		j.Progress(fmt.Sprintf("rolling %s back to revision %d", p.Target.Release, p.Revision), 20)
		rel, err := s.Releases.Rollback(ctx, p.Target, p.Revision, actor, opts, log)
		if err != nil {
			return nil, err
		}
		j.Progress(fmt.Sprintf("rolled back: new revision %d (%s)", rel.Version, rel.Info.Status), 100)
		return OpResult{Revision: rel.Version, Status: rel.Info.Status.String()}, nil
	case OpUninstall:
		details["keep_history"] = p.KeepHistory
		j.Progress(fmt.Sprintf("uninstalling %s", p.Target.Release), 20)
		resp, err := s.Releases.Uninstall(ctx, p.Target, p.KeepHistory, opts.Timeout, actor, log)
		if err != nil {
			return nil, err
		}
		info := ""
		if resp != nil {
			info, _ = clipText(resp.Info, 2000)
		}
		j.Progress("uninstalled", 100)
		return OpResult{Status: "uninstalled", Info: info}, nil
	}
	return nil, invalidf("unknown operation %q", p.Op)
}

// jobValues loads and verifies the encrypted values of a job.
func (s *Service) jobValues(ctx context.Context, jobID uuid.UUID, wantSHA string) (Values, error) {
	enc, err := s.q().GetHelmOperationValues(ctx, jobID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Values{}, errors.New("the values of this job are gone (already run?)")
	} else if err != nil {
		return Values{}, err
	}
	raw, err := s.sealer.Open(enc, valuesAAD(jobID))
	if err != nil {
		return Values{}, err
	}
	vals, err := ParseValues(string(raw), s.cfg.MaxValuesBytes)
	if err != nil {
		return Values{}, err
	}
	if vals.SHA256 != wantSHA {
		return Values{}, ErrPlanChanged
	}
	return vals, nil
}

func (s *Service) auditJob(ctx context.Context, action string, t Target, details map[string]any, err error) {
	e := audit.Entry{Actor: "system", Action: action, TargetKind: TargetRelease, TargetID: t.AuditTarget(),
		Details: details, Result: audit.ResultOK}
	if err != nil {
		e.Result, e.Error = audit.ResultError, clip(err.Error(), 1000)
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if aerr := s.audit.Write(actx, e); aerr != nil {
		s.log.Error("audit helm job outcome", "action", action, "err", aerr)
	}
}

// Run enqueues the periodic index refresh (helm.index_refresh_interval) and
// removes values of finished jobs until ctx ends.
func (s *Service) Run(ctx context.Context, e Engine) {
	cleanup := time.NewTicker(time.Hour)
	defer cleanup.Stop()
	var refresh <-chan time.Time
	if iv := s.cfg.IndexRefreshInterval.Duration; iv > 0 {
		t := time.NewTicker(iv)
		defer t.Stop()
		refresh = t.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-refresh:
			_, err := s.EnqueueRefresh(ctx, s.db, e, uuid.Nil, jobs.EnqueueOptions{CreatedBy: "system"})
			var dup *jobs.DuplicateError
			if err != nil && !errors.As(err, &dup) && ctx.Err() == nil {
				s.log.Error("enqueue helm index refresh", "err", err)
			}
		case <-cleanup.C:
			if n, err := s.q().DeleteOrphanedHelmOperationValues(ctx); err != nil && ctx.Err() == nil {
				s.log.Error("clean up helm job values", "err", err)
			} else if n > 0 {
				s.log.Info("removed values of finished helm jobs", "count", n)
			}
		}
	}
}
