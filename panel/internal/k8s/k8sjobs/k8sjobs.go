// Package k8sjobs registers the periodic Kubernetes jobs with the job engine
// and enqueues them:
//
//	k8s.rbac_reconcile  drift correction of the managed RBAC of every
//	                    connected cluster imported in mode full
//	                    (kubernetes.rbac_reconcile_interval, 0 disables it)
//	k8s.token_cleanup   deletes used/expired import tokens and expired or
//	                    revoked kubeconfig tokens older than
//	                    kubernetes.token_retention (hourly)
package k8sjobs

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/rbac"
)

// Job kinds.
const (
	KindRBACReconcile = rbac.JobKind
	KindTokenCleanup  = "k8s.token_cleanup" //nolint:gosec // G101: job kind, not a credential
)

// CleanupInterval of the token cleanup.
const CleanupInterval = time.Hour

// Engine is the part of *jobs.Engine used here.
type Engine interface {
	Register(kind string, h jobs.HandlerFunc, o jobs.KindOptions) error
	Enqueue(ctx context.Context, db sqlc.DBTX, kind string, payload any, o jobs.EnqueueOptions) (jobs.Record, error)
}

// Reconciler is *rbac.Service.
type Reconciler interface {
	ReconcileAll(ctx context.Context, connected func(uuid.UUID) bool) error
}

// Deps are the collaborators.
type Deps struct {
	Pool      *pgxpool.Pool
	Engine    Engine
	RBAC      Reconciler
	Connected func(uuid.UUID) bool // (*tunnel.Gateway).IsConnected
	Config    k8sconfig.Config
	Log       *slog.Logger
}

// Register registers both job kinds (before the engine runs).
func Register(d Deps) error {
	if d.Engine == nil || d.RBAC == nil {
		return errors.New("k8sjobs: engine and reconciler are required")
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if err := d.Engine.Register(KindRBACReconcile, func(ctx context.Context, _ *jobs.Job) (any, error) {
		return nil, d.RBAC.ReconcileAll(ctx, d.Connected)
	}, jobs.KindOptions{MaxAttempts: 1, Timeout: 15 * time.Minute}); err != nil {
		return err
	}
	return d.Engine.Register(KindTokenCleanup, func(ctx context.Context, _ *jobs.Job) (any, error) {
		if d.Pool == nil {
			return nil, errors.New("k8sjobs: pool is nil")
		}
		return Cleanup(ctx, sqlc.New(d.Pool), time.Now(), d.Config.TokenRetention.Duration)
	}, jobs.KindOptions{MaxAttempts: 3, Timeout: 5 * time.Minute})
}

// CleanupResult is the job result.
type CleanupResult struct {
	ImportTokens     int64 `json:"import_tokens"`
	KubeconfigTokens int64 `json:"kubeconfig_tokens"`
}

// Cleanup deletes stale tokens.
func Cleanup(ctx context.Context, q *sqlc.Queries, now time.Time, retention time.Duration) (CleanupResult, error) {
	if q == nil {
		return CleanupResult{}, errors.New("k8sjobs: queries is nil")
	}
	if retention < 0 {
		return CleanupResult{}, errors.New("k8sjobs: retention must not be negative")
	}
	before := now.Add(-retention)
	var r CleanupResult
	var err error
	if r.ImportTokens, err = q.DeleteStaleImportTokens(ctx, before); err != nil {
		return r, err
	}
	r.KubeconfigTokens, err = q.DeleteStaleKubeconfigTokens(ctx, before)
	return r, err
}

// Run enqueues the jobs at their intervals until ctx ends (deduplicated: at
// most one queued or running job per kind).
func Run(ctx context.Context, d Deps) {
	if d.Engine == nil || ctx.Err() != nil {
		return
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	enqueue := func(kind string) {
		_, err := d.Engine.Enqueue(ctx, d.Pool, kind, struct{}{}, jobs.EnqueueOptions{DedupeKey: kind, CreatedBy: "system"})
		var dup *jobs.DuplicateError
		if err != nil && !errors.As(err, &dup) && ctx.Err() == nil {
			d.Log.Error("enqueue kubernetes job", "kind", kind, "err", err)
		}
	}
	cleanup := time.NewTicker(CleanupInterval)
	defer cleanup.Stop()
	var reconcile <-chan time.Time
	if iv := d.Config.RBACReconcileInterval.Duration; iv > 0 {
		t := time.NewTicker(iv)
		defer t.Stop()
		reconcile = t.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-cleanup.C:
			enqueue(KindTokenCleanup)
		case <-reconcile:
			enqueue(KindRBACReconcile)
		}
	}
}
