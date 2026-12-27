package provisioning

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/kubedist"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// sweepPayload is the payload of KindSweep.
type sweepPayload struct{}

// SweepResult is the result of one sweep.
type SweepResult struct {
	ExpiredPlans      int64    `json:"expired_plans"`
	OrphanedRuns      int64    `json:"orphaned_runs"`
	RecoveredClusters int64    `json:"recovered_clusters,omitempty"`
	SyncedClusters    int      `json:"synced_clusters"`
	Snapshots         int      `json:"snapshots"`
	Pruned            int64    `json:"pruned"`
	Errors            []string `json:"errors,omitempty"`
}

// handleSweep is the job handler of KindSweep.
func (m *Manager) handleSweep(ctx context.Context, j *jobs.Job) (any, error) {
	var p sweepPayload
	if err := j.Decode(&p); err != nil {
		return nil, err
	}
	return m.Sweep(ctx)
}

// Sweep expires old plans, fails runs whose job ended or disappeared without
// finishing them (skipping open steps and recovering wedged cluster states),
// and syncs the etcd snapshots of active clusters that were not synced for
// Config.SnapshotSyncInterval (at most MaxSyncsPerSweep clusters).
func (m *Manager) Sweep(ctx context.Context) (SweepResult, error) {
	var res SweepResult
	var err error
	if res.ExpiredPlans, err = m.q.ProvExpireRuns(ctx); err != nil {
		return res, err
	}
	if res.OrphanedRuns, res.RecoveredClusters, err = m.recoverOrphaned(ctx); err != nil {
		return res, err
	}
	before := m.now().Add(-m.cfg.SnapshotSyncInterval.Duration)
	ids, err := m.q.ProvListSyncCandidates(ctx, sqlc.ProvListSyncCandidatesParams{SnapshotsSyncedAt: &before, Limit: int32(m.cfg.MaxSyncsPerSweep)})
	if err != nil {
		return res, err
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		n, pruned, err := m.SyncSnapshots(ctx, id)
		res.Snapshots += n
		res.Pruned += pruned
		if err != nil {
			res.Errors = append(res.Errors, clip(fmt.Sprintf("%s: %v", id, err), 500))
			m.d.Log.Warn("etcd snapshot sync", "cluster", id, "err", err)
			continue
		}
		res.SyncedClusters++
	}
	return res, nil
}

// recoverOrphaned marks queued/running provisioning runs terminal when their
// job ended or disappeared, skips any open steps left behind by terminal runs,
// and moves k8s_provisioning rows out of transitional states when no active run
// exists for the cluster.
func (m *Manager) recoverOrphaned(ctx context.Context) (int64, int64, error) {
	var runs, clusters int64
	err := pgx.BeginFunc(ctx, m.d.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE k8s_provisioning_runs AS r
			SET status = CASE WHEN j.state = 'canceled' THEN 'canceled' ELSE 'failed' END,
			    error = CASE
			        WHEN r.error <> '' THEN r.error
			        WHEN j.job_row_id IS NULL THEN 'job missing or removed'
			        ELSE 'job ' || j.state || CASE WHEN COALESCE(j.error, '') <> '' THEN ': ' || left(j.error, 500) ELSE '' END
			    END,
			    finished_at = now(),
			    secrets_enc = NULL
			FROM (
			    SELECT r2.id, j2.id AS job_row_id, j2.state, j2.error
			    FROM k8s_provisioning_runs AS r2
			    LEFT JOIN jobs AS j2 ON j2.id = r2.job_id
			    WHERE r2.status IN ('queued', 'running')
			      AND (j2.id IS NULL OR j2.state IN ('succeeded', 'failed', 'canceled'))
			    FOR UPDATE OF r2
			) AS j
			WHERE r.id = j.id AND r.status IN ('queued', 'running')`)
		if err != nil {
			return err
		}
		runs = tag.RowsAffected()

		if _, err := tx.Exec(ctx, `
			UPDATE k8s_provisioning_steps AS s
			SET status = 'skipped', finished_at = now()
			FROM k8s_provisioning_runs AS r
			WHERE s.run_id = r.id
			  AND r.status IN ('failed', 'canceled', 'expired')
			  AND s.status IN ('pending', 'running')`); err != nil {
			return err
		}

		ctag, err := tx.Exec(ctx, `
			UPDATE k8s_provisioning AS p
			SET state = CASE
			        WHEN COALESCE((
			            SELECT r.status
			            FROM k8s_provisioning_runs AS r
			            WHERE r.cluster_id = p.cluster_id AND r.status NOT IN ('planned', 'expired')
			            ORDER BY r.id DESC
			            LIMIT 1
			        ), '') = 'succeeded' THEN 'active'
			        WHEN p.state IN ('provisioning', 'restoring') THEN 'failed'
			        ELSE 'active'
			    END,
			    error = CASE
			        WHEN COALESCE((
			            SELECT r.status
			            FROM k8s_provisioning_runs AS r
			            WHERE r.cluster_id = p.cluster_id AND r.status NOT IN ('planned', 'expired')
			            ORDER BY r.id DESC
			            LIMIT 1
			        ), '') = 'succeeded' THEN ''
			        WHEN p.error <> '' THEN p.error
			        ELSE left(COALESCE(NULLIF((
			            SELECT r.operation || ' run ' || r.id::text || ': ' || r.error
			            FROM k8s_provisioning_runs AS r
			            WHERE r.cluster_id = p.cluster_id AND r.status IN ('failed', 'canceled')
			            ORDER BY r.id DESC
			            LIMIT 1
			        ), ''), 'recovered orphaned ' || p.state || ' state (no active provisioning run)'), 2000)
			    END,
			    updated_at = now()
			WHERE p.state IN ('provisioning', 'changing', 'upgrading', 'restoring')
			  AND NOT EXISTS (
			      SELECT 1 FROM k8s_provisioning_runs AS r
			      WHERE r.cluster_id = p.cluster_id AND r.status IN ('queued', 'running')
			  )`)
		if err != nil {
			return err
		}
		clusters = ctag.RowsAffected()
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	if runs > 0 || clusters > 0 {
		m.d.Log.Warn("recovered orphaned provisioning state", "runs", runs, "clusters", clusters)
	}
	return runs, clusters, nil
}

// snapshotKind classifies a listed snapshot by its name prefix.
func snapshotKind(name string) string {
	switch {
	case strings.HasPrefix(name, "manual"):
		return SnapshotManual
	case strings.HasPrefix(name, "pre-upgrade"):
		return SnapshotPreUpgrade
	}
	return SnapshotScheduled
}

// SyncSnapshots lists the etcd snapshots of a cluster on its connected
// control-plane servers (local) and, when configured, in S3, records new
// ones and removes records of snapshots the distribution pruned (retention).
// Servers that are not connected keep their records.
func (m *Manager) SyncSnapshots(ctx context.Context, clusterID uuid.UUID) (int, int64, error) {
	c, err := m.GetCluster(ctx, clusterID)
	if err != nil {
		return 0, 0, err
	}
	meta := kubedist.RunMeta{RequestedBy: "system:" + KindSweep}
	var count int
	var pruned int64
	var errs []error
	var s3From uuid.UUID
	for _, n := range c.Nodes {
		if n.Role != kubedist.RoleControlPlane || !m.d.Agent.Connected(n.ServerID) {
			continue
		}
		if s3From == uuid.Nil {
			s3From = n.ServerID
		}
		list, err := m.listSnapshots(ctx, c, n.ServerID, nil, meta)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", n.NodeName, err))
			continue
		}
		locs := make([]string, 0, len(list))
		for _, sn := range list {
			if err := m.insertSnapshot(ctx, c.ID, n.ServerID, kubedist.StorageLocal, nil, sn, snapshotKind(sn.Name), "system"); err != nil {
				return count, pruned, err
			}
			locs = append(locs, kubedist.SnapshotLocation(kubedist.StorageLocal, n.ServerID, nil, sn.Name))
			count++
		}
		p, err := m.q.ProvDeleteMissingLocalSnapshots(ctx, sqlc.ProvDeleteMissingLocalSnapshotsParams{K8sClusterID: c.ID,
			ServerID: uuid.NullUUID{UUID: n.ServerID, Valid: true}, Locations: locs})
		if err != nil {
			return count, pruned, err
		}
		pruned += p
	}
	if c.S3Configured && c.Config.EtcdSnapshots != nil && c.Config.EtcdSnapshots.S3 != nil && s3From != uuid.Nil {
		target := *c.Config.EtcdSnapshots.S3
		list, err := m.listSnapshots(ctx, c, s3From, &target, meta)
		if err != nil {
			errs = append(errs, fmt.Errorf("s3: %w", err))
		} else {
			locs := make([]string, 0, len(list))
			for _, sn := range list {
				if err := m.insertSnapshot(ctx, c.ID, s3From, kubedist.StorageS3, &target, sn, snapshotKind(sn.Name), "system"); err != nil {
					return count, pruned, err
				}
				locs = append(locs, kubedist.SnapshotLocation(kubedist.StorageS3, s3From, &target, sn.Name))
				count++
			}
			p, err := m.q.ProvDeleteMissingS3Snapshots(ctx, sqlc.ProvDeleteMissingS3SnapshotsParams{K8sClusterID: c.ID, Locations: locs})
			if err != nil {
				return count, pruned, err
			}
			pruned += p
		}
	}
	if s3From == uuid.Nil {
		errs = append(errs, errors.New("no control-plane server connected"))
	}
	if len(errs) == 0 {
		if err := m.q.ProvTouchSnapshotsSynced(ctx, c.ID); err != nil {
			return count, pruned, err
		}
	}
	return count, pruned, errors.Join(errs...)
}

func (m *Manager) listSnapshots(ctx context.Context, c Cluster, sid uuid.UUID, s3 *kubedist.S3Target, meta kubedist.RunMeta) ([]kubedist.SnapshotInfo, error) {
	op := kubedist.NodeOp{Kind: kubedist.OpEtcdSnapshotList, Distribution: c.Distribution, S3: s3}
	if s3 != nil {
		sec, err := m.clusterSecretsOf(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		t := *s3
		t.AccessKey, t.SecretKey = sec.S3AccessKey, sec.S3SecretKey
		op.S3 = &t
	}
	if err := op.Validate(); err != nil {
		return nil, err
	}
	if err := op.ValidateRuntime(); err != nil {
		return nil, err
	}
	actx, cancel := context.WithTimeout(ctx, m.cfg.Timeouts.Action.Duration)
	defer cancel()
	res, err := m.d.Agent.Run(actx, sid, op, meta)
	if err != nil {
		return nil, err
	}
	return res.Snapshots, nil
}

func (m *Manager) clusterSecretsOf(ctx context.Context, id uuid.UUID) (secrets, error) {
	row, err := m.q.ProvGetProvisioning(ctx, id)
	if err != nil {
		return secrets{}, err
	}
	return m.clusterSecrets(id, row.SecretsEnc)
}

// Sweeper enqueues KindSweep every Config.SweepInterval (deduplicated: one
// sweep at a time across panel instances).
type Sweeper struct {
	q        JobQueue
	db       sqlc.DBTX
	interval time.Duration
	m        *Manager
}

// Sweeper returns the scheduler of the sweep job; db is used for Enqueue
// (the pool).
func (m *Manager) Sweeper() *Sweeper {
	return &Sweeper{q: m.d.Jobs, db: m.d.Pool, interval: m.cfg.SweepInterval.Duration, m: m}
}

// Run enqueues a sweep now and then every interval until ctx ends.
func (s *Sweeper) Run(ctx context.Context) {
	t := time.NewTicker(s.interval)
	defer t.Stop()
	for {
		if err := s.Tick(ctx); err != nil && ctx.Err() == nil {
			s.m.d.Log.Warn("enqueue etcd snapshot sweep", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick enqueues one sweep unless one is pending.
func (s *Sweeper) Tick(ctx context.Context) error {
	_, err := s.q.Enqueue(ctx, s.db, KindSweep, sweepPayload{}, jobs.EnqueueOptions{DedupeKey: KindSweep, CreatedBy: "system"})
	var dup *jobs.DuplicateError
	if errors.As(err, &dup) {
		return nil
	}
	return err
}
