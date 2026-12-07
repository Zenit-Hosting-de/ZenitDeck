package nodes

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// KindDrain is the job kind of a node drain.
const KindDrain = "k8s.node_drain"

// Audit actions.
const (
	ActionCordon      = "k8s.node.cordon"
	ActionUncordon    = "k8s.node.uncordon"
	ActionDrain       = "k8s.node.drain"
	ActionDrainResult = "k8s.node.drain_result"
	ActionLabels      = "k8s.node.labels"
	ActionTaints      = "k8s.node.taints"
	// TargetNode is the audit target kind ("<cluster-id>/<node>").
	TargetNode = "k8s_node"
)

// TargetID is the audit target id of a node.
func TargetID(clusterID uuid.UUID, node string) string { return clusterID.String() + "/" + node }

// DrainPayload is the payload of a drain job.
type DrainPayload struct {
	ClusterID uuid.UUID `json:"cluster_id"`
	Node      string    `json:"node"`
	// Actor is the ZenitDeck username; its role is resolved when the job runs.
	Actor              string `json:"actor"`
	DeleteEmptyDirData bool   `json:"delete_emptydir_data,omitempty"`
	Force              bool   `json:"force,omitempty"`
	TimeoutSeconds     int    `json:"timeout_seconds,omitempty"`
	GracePeriodSeconds int    `json:"grace_period_seconds"`
	// AuditID links the result entry to the request entry.
	AuditID string `json:"audit_id,omitempty"`
}

// Engine is the part of *jobs.Engine used here.
type Engine interface {
	Register(kind string, h jobs.HandlerFunc, o jobs.KindOptions) error
	Enqueue(ctx context.Context, db sqlc.DBTX, kind string, payload any, o jobs.EnqueueOptions) (jobs.Record, error)
}

// Auditor writes audit entries (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
	WriteTx(ctx context.Context, tx pgx.Tx, e audit.Entry) error
}

// DrainJobs registers and enqueues drain jobs.
type DrainJobs struct {
	Svc     *Service
	Drainer *Drainer
	Users   UserResolver
	Audit   Auditor
	Engine  Engine
}

// Register registers the job kind (before the engine runs). A drain is
// idempotent: after a panel crash it is run again (LeaseRequeue).
func (j *DrainJobs) Register() error {
	if j.Svc == nil || j.Drainer == nil || j.Users == nil || j.Audit == nil || j.Engine == nil {
		return errors.New("nodes: drain jobs need service, drainer, users, audit and engine")
	}
	return j.Engine.Register(KindDrain, j.run, jobs.KindOptions{
		MaxAttempts: 2, Timeout: j.Svc.cfg.MaxDrainTimeout.Duration + 5*time.Minute, OnLeaseExpiry: jobs.LeaseRequeue,
	})
}

// Validate checks a drain request and normalizes the timeout.
func (j *DrainJobs) Validate(p *DrainPayload) error {
	if p.ClusterID == uuid.Nil {
		return invalidf("invalid cluster id")
	}
	if err := ValidateNodeName(p.Node); err != nil {
		return err
	}
	if p.Actor == "" {
		return invalidf("missing actor")
	}
	maxT := int(j.Svc.cfg.MaxDrainTimeout.Seconds())
	if p.TimeoutSeconds < 0 || p.TimeoutSeconds > maxT {
		return invalidf("timeout_seconds must be between 0 and %d", maxT)
	}
	if p.TimeoutSeconds == 0 {
		p.TimeoutSeconds = int(j.Svc.cfg.DrainTimeout.Seconds())
	}
	if p.GracePeriodSeconds < -1 || p.GracePeriodSeconds > 3600 {
		return invalidf("grace_period_seconds must be between -1 and 3600")
	}
	return nil
}

// Enqueue checks the cluster (exists, writable, connected) and enqueues the
// drain job in db (the caller's transaction with the audit entry). At most
// one drain per node runs at a time (jobs.DuplicateError).
func (j *DrainJobs) Enqueue(ctx context.Context, db sqlc.DBTX, p DrainPayload, createdByID uuid.UUID) (jobs.Record, error) {
	if err := j.Validate(&p); err != nil {
		return jobs.Record{}, err
	}
	if _, err := j.Svc.cluster(ctx, p.ClusterID, true); err != nil {
		return jobs.Record{}, err
	}
	return j.Engine.Enqueue(ctx, db, KindDrain, p, jobs.EnqueueOptions{
		DedupeKey: "k8s.node_drain:" + TargetID(p.ClusterID, p.Node), CreatedBy: p.Actor, CreatedByID: createdByID,
		TargetKind: TargetNode, TargetID: TargetID(p.ClusterID, p.Node),
	})
}

func (j *DrainJobs) run(ctx context.Context, job *jobs.Job) (any, error) {
	var p DrainPayload
	if err := job.Decode(&p); err != nil {
		return nil, err
	}
	return j.execute(ctx, p, job.ID, job.CreatedByID, job)
}

// execute drains and audits the result.
func (j *DrainJobs) execute(ctx context.Context, p DrainPayload, jobID uuid.UUID, createdBy uuid.NullUUID, progress Progress) (DrainResult, error) {
	res, err := j.drain(ctx, p, progress)
	entry := audit.Entry{ActorUserID: createdBy, Actor: p.Actor, Action: ActionDrainResult, TargetKind: TargetNode,
		TargetID: TargetID(p.ClusterID, p.Node), Result: audit.ResultOK,
		Details: map[string]any{"job_id": jobID.String(), "evicted": len(res.Evicted), "skipped_daemonset": len(res.SkippedDaemonSet)}}
	if p.AuditID != "" {
		entry.Details[audit.DetailAuditID] = p.AuditID
	}
	if err != nil {
		entry.Result, entry.Error = audit.ResultError, clip(err.Error(), 1000)
		entry.Details["remaining"] = len(res.Remaining)
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if aerr := j.Audit.Write(actx, entry); aerr != nil {
		j.Svc.d.Log.Error("audit drain result", "err", aerr)
	}
	if err != nil {
		return res, err
	}
	return res, nil
}

func (j *DrainJobs) drain(ctx context.Context, p DrainPayload, progress Progress) (DrainResult, error) {
	res := DrainResult{Node: p.Node}
	if err := j.Validate(&p); err != nil {
		return res, err
	}
	a, err := j.Users.ResolveActor(ctx, p.Actor)
	if err != nil {
		return res, fmt.Errorf("actor %s: %w", p.Actor, err)
	}
	_, cs, err := j.Svc.userClient(ctx, p.ClusterID, a)
	if err != nil {
		return res, err
	}
	res, err = j.Drainer.Drain(ctx, cs, p.Node, DrainOptions{DeleteEmptyDirData: p.DeleteEmptyDirData, Force: p.Force,
		GracePeriodSeconds: p.GracePeriodSeconds, Timeout: time.Duration(p.TimeoutSeconds) * time.Second}, progress)
	if err != nil && !errors.Is(err, ErrDrainTimeout) && !errors.Is(err, ErrDrainBlocked) && !errors.Is(err, ErrNodeNotFound) {
		err = mapErr(err)
	}
	return res, err
}
