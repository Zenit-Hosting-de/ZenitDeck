package updates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Store is the database access of the package (implemented by *sqlc.Queries).
type Store interface {
	GetServer(ctx context.Context, id uuid.UUID) (sqlc.Server, error)
	ListServerLabels(ctx context.Context) ([]sqlc.ServerLabel, error)
	ListServerUpdates(ctx context.Context) ([]sqlc.ListServerUpdatesRow, error)
	ListRefreshCandidates(ctx context.Context) ([]sqlc.ListRefreshCandidatesRow, error)
	UpsertServerUpdates(ctx context.Context, arg sqlc.UpsertServerUpdatesParams) error
	SetServerRebootStatus(ctx context.Context, arg sqlc.SetServerRebootStatusParams) error
	SetServerRefreshError(ctx context.Context, arg sqlc.SetServerRefreshErrorParams) error
	SetServerLastUpgrade(ctx context.Context, arg sqlc.SetServerLastUpgradeParams) error
}

var _ Store = (*sqlc.Queries)(nil)

// JobQueue is the subset of *jobs.Engine used by updates.
type JobQueue interface {
	Enqueue(ctx context.Context, db sqlc.DBTX, kind string, payload any, o jobs.EnqueueOptions) (jobs.Record, error)
	Get(ctx context.Context, id uuid.UUID) (jobs.Record, error)
	List(ctx context.Context, f jobs.ListFilter) ([]jobs.Record, error)
	Cancel(ctx context.Context, id uuid.UUID, by string) (jobs.Record, error)
	Watch(ctx context.Context, id uuid.UUID, afterSeq int64, send func(jobs.Event) error) error
}

var _ JobQueue = (*jobs.Engine)(nil)

// Auditor writes audit entries (implemented by *audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
	WriteTx(ctx context.Context, tx pgx.Tx, e audit.Entry) error
}

var _ Auditor = (*audit.Logger)(nil)

// RunnerDeps are the dependencies of the job handlers.
type RunnerDeps struct {
	Store    Store
	Agents   AgentClient
	Jobs     JobQueue
	Audit    Auditor
	Progress *ProgressRouter  // nil: upgrade output is not streamed
	Conns    ConnectionEvents // nil: reboot wait polls only
	Log      *slog.Logger
	// Reboots records reboots in progress for the alert evaluator (nil: not
	// recorded).
	Reboots *PlannedReboots
	// Metrics records zenitdeck_update_refreshes_total and
	// zenitdeck_update_installs_total (nil: not exported).
	Metrics *telemetry.Metrics
}

// Runner implements the job handlers updates.refresh, updates.install and
// updates.reboot.
type Runner struct {
	RunnerDeps
	cfg   Config
	hooks []RebootHook
	now   func() time.Time
	// downMargin is rebootDownMargin (shorter in tests).
	downMargin time.Duration
}

// NewRunner creates the handlers.
func NewRunner(d RunnerDeps, cfg Config) (*Runner, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if d.Store == nil || d.Agents == nil || d.Jobs == nil || d.Audit == nil || d.Log == nil {
		return nil, errors.New("updates: missing runner dependency")
	}
	d.Metrics = telemetry.Discard(d.Metrics)
	return &Runner{RunnerDeps: d, cfg: cfg, now: time.Now, downMargin: rebootDownMargin}, nil
}

// AddRebootHook adds a hook run around every reboot (in registration order
// before, in reverse order after). Phase 2 adds Kubernetes cordon/drain.
// Must be called before the engine runs.
func (r *Runner) AddRebootHook(h RebootHook) { r.hooks = append(r.hooks, h) }

// Register registers the handlers with the engine.
func (r *Runner) Register(e *jobs.Engine) error {
	regs := []struct {
		kind string
		h    func(context.Context, *task) (any, error)
		o    jobs.KindOptions
	}{
		// Refreshing is idempotent: requeue after a crash, retry transient errors.
		{KindRefresh, r.refresh, jobs.KindOptions{MaxAttempts: 3, Timeout: r.cfg.RefreshTimeout.Duration + 2*r.cfg.ActionTimeout.Duration,
			OnLeaseExpiry: jobs.LeaseRequeue}},
		// Installing and rebooting must not be repeated blindly after a crash.
		{KindInstall, r.install, jobs.KindOptions{MaxAttempts: r.cfg.BusyMaxAttempts,
			Timeout: r.cfg.InstallJobTimeout(), OnLeaseExpiry: jobs.LeaseFail}},
		{KindReboot, r.reboot, jobs.KindOptions{MaxAttempts: r.cfg.BusyMaxAttempts,
			Timeout: r.cfg.RebootJobTimeout(), OnLeaseExpiry: jobs.LeaseFail}},
		// An agent self-update replaces the agent binary: never repeated
		// blindly (the agent's rollback timer covers a lost panel).
		{KindAgentUpdate, r.agentUpdate, jobs.KindOptions{MaxAttempts: 1,
			Timeout: r.cfg.AgentUpdateJobTimeout(), OnLeaseExpiry: jobs.LeaseFail}},
	}
	for _, reg := range regs {
		h := reg.h
		if err := e.Register(reg.kind, func(ctx context.Context, j *jobs.Job) (any, error) {
			return h(ctx, taskFromJob(j))
		}, reg.o); err != nil {
			return err
		}
	}
	return nil
}

// output receives progress and log lines of a running job (*jobs.Job).
type output interface {
	Progress(msg string, percent int)
	Log(msg string)
}

// task is the handler view of a job (separate from *jobs.Job for tests).
type task struct {
	id        uuid.UUID
	createdBy string
	payload   json.RawMessage
	out       output
}

func taskFromJob(j *jobs.Job) *task {
	return &task{id: j.ID, createdBy: j.CreatedBy, payload: j.Payload, out: j}
}

func (t *task) decode(v any) error {
	dec := json.NewDecoder(strings.NewReader(string(t.payload)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid job payload: %w", err)
	}
	return nil
}

func (t *task) auditID() string { return "job:" + t.id.String() }

// ---------------------------------------------------------------------------
// updates.refresh

// RefreshResult is the result of updates.refresh.
type RefreshResult struct {
	Total          int  `json:"total"`
	Security       int  `json:"security"`
	RebootRequired bool `json:"reboot_required"`
}

func (r *Runner) refresh(ctx context.Context, t *task) (res any, err error) {
	defer func() {
		if ctx.Err() != nil && err != nil {
			return // interrupted (shutdown, cancel): no outcome
		}
		result := telemetry.ResultOK
		if err != nil {
			result = telemetry.ResultError
		}
		r.Metrics.UpdateRefreshes.WithLabelValues(result).Inc()
	}()
	return r.doRefresh(ctx, t)
}

func (r *Runner) doRefresh(ctx context.Context, t *task) (any, error) {
	var p RefreshPayload
	if err := t.decode(&p); err != nil {
		return nil, err
	}
	if p.ServerID == uuid.Nil {
		return nil, errors.New("server_id missing")
	}
	t.out.Progress("refreshing package metadata", 10)
	res, err := r.pkg(ctx, p.ServerID, t.createdBy, t.auditID(), &agentv1.PackageAction{
		Op: &agentv1.PackageAction_Refresh_{Refresh: &agentv1.PackageAction_Refresh{}},
	}, r.cfg.RefreshTimeout.Duration, nil)
	if err == nil && res.GetUpgrades() == nil {
		err = errors.New("agent returned no upgrade list")
	}
	if err != nil {
		r.storeRefreshError(p.ServerID, err)
		return nil, r.transient(err, true)
	}
	t.out.Progress("checking reboot status", 70)
	info, err := r.rebootStatus(ctx, p.ServerID, t)
	if err != nil {
		r.storeRefreshError(p.ServerID, err)
		return nil, r.transient(err, true)
	}
	out, err := r.storeRefresh(ctx, p.ServerID, res.GetUpgrades(), info)
	if err != nil {
		return nil, jobs.Retryable(err)
	}
	t.out.Progress(fmt.Sprintf("%d updates available (%d security)", out.Total, out.Security), 100)
	return out, nil
}

func (r *Runner) rebootStatus(ctx context.Context, serverID uuid.UUID, t *task) (*agentv1.RebootInfo, error) {
	res, err := r.pkg(ctx, serverID, t.createdBy, t.auditID(), &agentv1.PackageAction{
		Op: &agentv1.PackageAction_RebootStatus_{RebootStatus: &agentv1.PackageAction_RebootStatus{}},
	}, r.cfg.ActionTimeout.Duration, nil)
	if err != nil {
		return nil, err
	}
	if res.GetRebootInfo() == nil {
		return nil, errors.New("agent returned no reboot info")
	}
	return res.GetRebootInfo(), nil
}

// refreshAfterChange re-reads upgrades (without a metadata refresh) and the
// reboot status after an upgrade or reboot. Failures are logged to the job.
func (r *Runner) refreshAfterChange(ctx context.Context, serverID uuid.UUID, t *task) *agentv1.RebootInfo {
	info, err := r.refreshState(ctx, serverID, t)
	if err != nil {
		t.out.Log(err.Error())
		return nil
	}
	return info
}

// refreshState re-reads upgrades and the reboot status and stores them.
func (r *Runner) refreshState(ctx context.Context, serverID uuid.UUID, t *task) (*agentv1.RebootInfo, error) {
	res, err := r.pkg(ctx, serverID, t.createdBy, t.auditID(), &agentv1.PackageAction{
		Op: &agentv1.PackageAction_ListUpgrades_{ListUpgrades: &agentv1.PackageAction_ListUpgrades{}},
	}, r.cfg.ActionTimeout.Duration, nil)
	if err == nil && res.GetUpgrades() == nil {
		err = errors.New("agent returned no upgrade list")
	}
	if err != nil {
		return nil, fmt.Errorf("could not refresh the update list: %w", err)
	}
	info, err := r.rebootStatus(ctx, serverID, t)
	if err != nil {
		return nil, fmt.Errorf("could not read the reboot status: %w", err)
	}
	if _, err := r.storeRefresh(ctx, serverID, res.GetUpgrades(), info); err != nil {
		r.Log.Error("store update state", "server_id", serverID, "err", err)
	}
	return info, nil
}

func (r *Runner) storeRefresh(ctx context.Context, serverID uuid.UUID, list *agentv1.UpgradeList, info *agentv1.RebootInfo) (RefreshResult, error) {
	ups, sec := fromAgentUpgrades(list.GetUpgrades(), r.cfg.MaxStoredUpdates)
	refreshed := r.now().UTC()
	if t := list.GetRefreshedAt(); t != nil && t.IsValid() && t.AsTime().Before(refreshed.Add(time.Minute)) {
		refreshed = t.AsTime().UTC()
	}
	reasons := cleanList(info.GetReasons(), 100, 256)
	err := r.Store.UpsertServerUpdates(ctx, sqlc.UpsertServerUpdatesParams{
		ServerID: serverID, Manager: clean(list.GetManager(), 32), Updates: mustJSON(ups),
		SecurityCount: int32(sec), TotalCount: int32(len(ups)), SecurityInfoAvailable: list.GetSecurityInfoAvailable(),
		RebootRequired: info.GetRequired(), RebootReasons: mustJSON(reasons), RefreshedAt: &refreshed,
	})
	if err != nil {
		return RefreshResult{}, fmt.Errorf("store update state: %w", err)
	}
	return RefreshResult{Total: len(ups), Security: sec, RebootRequired: info.GetRequired()}, nil
}

func (r *Runner) storeRefreshError(serverID uuid.UUID, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if serr := r.Store.SetServerRefreshError(ctx, sqlc.SetServerRefreshErrorParams{
		ServerID: serverID, RefreshError: clean(err.Error(), 500),
	}); serr != nil && !errors.Is(serr, pgx.ErrNoRows) {
		r.Log.Warn("store refresh error", "server_id", serverID, "err", serr)
	}
}

// ---------------------------------------------------------------------------
// updates.install

func (r *Runner) install(ctx context.Context, t *task) (any, error) {
	var p InstallPayload
	if err := t.decode(&p); err != nil {
		return nil, err
	}
	if err := p.validate(r.cfg.MaxNames); err != nil {
		return nil, err
	}
	if err := r.waitForExclusive(ctx, p.ServerID, t); err != nil {
		return nil, err
	}
	if !r.Agents.IsConnected(p.ServerID) {
		err := errors.New("server is not connected")
		r.Metrics.UpdateInstalls.WithLabelValues(telemetry.InstallFailed).Inc()
		r.auditJob(ctx, t, "updates.install.finished", p.ServerID, map[string]any{"mode": p.Mode}, err)
		return nil, err
	}
	sum := lastUpgrade{JobID: t.id.String(), StartedAt: r.now().UTC(), Mode: p.Mode, RequestedBy: p.RequestedBy}

	t.out.Progress("installing updates", 0)
	res, err := r.pkg(ctx, p.ServerID, p.RequestedBy, t.auditID(), &agentv1.PackageAction{
		Op: &agentv1.PackageAction_Upgrade_{Upgrade: &agentv1.PackageAction_Upgrade{
			Mode: modeToAgent(p.Mode), Names: p.Names, Autoremove: p.Autoremove,
			TimeoutSeconds: uint32(r.cfg.UpgradeTimeout.Seconds()),
		}},
	}, r.cfg.UpgradeTimeout.Duration+r.cfg.ActionTimeout.Duration, func(pr *agentv1.ActionProgress) {
		pct := int(pr.GetPercent())
		if pct > 100 {
			pct = -1
		}
		// The upgrade is 0..80 % of the job; reboot and refresh follow.
		if pct >= 0 {
			pct = pct * 80 / 100
		}
		t.out.Progress(pr.GetMessage(), pct)
	})
	if err != nil && isBusy(err) {
		t.out.Log("another package operation is running on the server; retrying later")
		return nil, jobs.RetryAfter(err, r.cfg.BusyRetryDelay.Duration)
	}
	if err != nil && errors.Is(err, gateway.ErrDisconnected) && ctx.Err() == nil {
		// The upgrade is not idempotent and may still be running on the
		// agent (its late result is discarded by the gateway).
		return r.upgradeOutcomeUnknown(ctx, t, p.ServerID, sum)
	}
	if err == nil && res.GetUpgradeReport() == nil {
		err = errors.New("agent returned no upgrade report")
	}
	if err != nil {
		sum.Status, sum.FinishedAt = statusOf(ctx, err), r.now().UTC()
		sum.Error = clean(err.Error(), 1000)
		if sum.Status == StatusUnknown {
			sum.Error = jobs.ShutdownOutcomeUnknown
		}
		r.storeLastUpgrade(p.ServerID, sum)
		r.auditJob(ctx, t, "updates.install.finished", p.ServerID, sum.auditDetails(), err)
		return sum, err
	}
	rep := res.GetUpgradeReport()
	sum.Upgraded = cleanList(rep.GetUpgraded(), maxListedPackages, 128)
	sum.UpgradedCount = len(rep.GetUpgraded())
	sum.Failed = cleanList(rep.GetFailed(), maxListedPackages, 128)
	sum.RebootRequired = rep.GetRebootRequired()
	for _, line := range lastLines(rep.GetLogTail(), 20) {
		t.out.Log(line)
	}
	t.out.Progress(fmt.Sprintf("%d packages upgraded", sum.UpgradedCount), 80)

	var jobErr error
	if len(sum.Failed) > 0 {
		jobErr = fmt.Errorf("%d packages failed to upgrade", len(rep.GetFailed()))
		sum.Status, sum.Error = StatusFailed, jobErr.Error()
	} else {
		sum.Status = StatusSucceeded
	}

	info := r.refreshAfterChange(ctx, p.ServerID, t)
	if info.GetRequired() {
		sum.RebootRequired = true
	}

	doReboot := p.RebootPolicy == RebootAlways || (p.RebootPolicy == RebootIfRequired && sum.RebootRequired)
	switch {
	case doReboot && jobErr != nil:
		t.out.Log("not rebooting because the upgrade failed")
	case doReboot:
		t.out.Progress("rebooting", 85)
		if err := r.rebootSequence(ctx, t, p.ServerID, p.RequestedBy, r.cfg.RebootDelay.Duration); err != nil {
			jobErr = fmt.Errorf("reboot: %w", err)
			sum.Status, sum.Error = StatusFailed, clean(jobErr.Error(), 1000)
		} else {
			sum.Rebooted = true
			if info := r.refreshAfterChange(ctx, p.ServerID, t); info != nil {
				sum.RebootRequired = info.GetRequired()
			}
		}
	case p.RebootPolicy == RebootIfRequired:
		t.out.Log("no reboot required")
	}
	sum.FinishedAt = r.now().UTC()
	r.storeLastUpgrade(p.ServerID, sum)
	r.auditJob(ctx, t, "updates.install.finished", p.ServerID, sum.auditDetails(), jobErr)
	if jobErr == nil {
		t.out.Progress("done", 100)
	}
	return sum, jobErr
}

func (l lastUpgrade) auditDetails() map[string]any {
	return map[string]any{"job_id": l.JobID, "mode": l.Mode, "upgraded_count": l.UpgradedCount,
		"failed_count": len(l.Failed), "rebooted": l.Rebooted, "requested_by": l.RequestedBy}
}

// Upgrade summary states (server_updates.last_upgrade.status).
const (
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
	StatusCanceled  = "canceled"
	// StatusUnknown: the upgrade was interrupted (agent disconnect, panel
	// shutdown) and its outcome is not known.
	StatusUnknown = "unknown"
)

func statusOf(ctx context.Context, err error) string {
	switch {
	case errors.Is(context.Cause(ctx), jobs.ErrCanceled) || errors.Is(err, jobs.ErrCanceled):
		return StatusCanceled
	case errors.Is(context.Cause(ctx), jobs.ErrShutdown):
		// Interrupted by the panel shutdown, not failed: the engine records
		// the job as "outcome unknown" (lease policy fail).
		return StatusUnknown
	}
	return StatusFailed
}

// upgradeOutcomeUnknown handles a disconnect of the agent during the upgrade:
// it waits for the agent to reconnect (updates.reconnect_timeout), re-reads
// the package state (retrying busy answers within the busy budget, the
// upgrade may still be running) and records the upgrade as "unknown" instead
// of a stale failure. The job fails either way: whether the upgrade
// completed is not known.
func (r *Runner) upgradeOutcomeUnknown(ctx context.Context, t *task, serverID uuid.UUID, sum lastUpgrade) (any, error) {
	t.out.Log("agent disconnected during the upgrade: outcome unknown, waiting for the agent")
	t.out.Progress("agent disconnected; waiting for it to reconnect", -1)
	sum.Status = StatusUnknown
	finish := func(jobErr error) (any, error) {
		sum.Error, sum.FinishedAt = clean(jobErr.Error(), 1000), r.now().UTC()
		r.storeLastUpgrade(serverID, sum)
		r.auditJob(ctx, t, "updates.install.finished", serverID, sum.auditDetails(), jobErr)
		return sum, jobErr
	}
	if err := r.waitConnected(ctx, serverID, r.now().Add(r.cfg.ReconnectTimeout.Duration)); err != nil {
		return finish(fmt.Errorf("upgrade outcome unknown: the agent disconnected during the upgrade and %w", err))
	}
	t.out.Log("agent reconnected; re-reading the package state")
	info, err := r.refreshWhenIdle(ctx, serverID, t)
	if err != nil {
		return finish(fmt.Errorf("upgrade outcome unknown: the agent disconnected during the upgrade; re-reading the package state failed: %w", err))
	}
	sum.RebootRequired = info.GetRequired()
	t.out.Progress("package state re-read after the reconnect", 80)
	return finish(errors.New("upgrade outcome unknown: the agent disconnected during the upgrade; the package state was re-read after it reconnected"))
}

// refreshWhenIdle re-reads upgrades and reboot status like refreshAfterChange
// and retries "busy" answers (another package operation, e.g. the interrupted
// upgrade, is still running) up to updates.busy_max_attempts times with
// updates.busy_retry_delay in between.
func (r *Runner) refreshWhenIdle(ctx context.Context, serverID uuid.UUID, t *task) (*agentv1.RebootInfo, error) {
	for attempt := 1; ; attempt++ {
		info, err := r.refreshState(ctx, serverID, t)
		if err == nil || !isBusy(err) || attempt >= r.cfg.BusyMaxAttempts {
			return info, err
		}
		t.out.Log(fmt.Sprintf("package manager still busy on the server; trying again in %s", r.cfg.BusyRetryDelay.Duration))
		if err := sleepCtx(ctx, r.cfg.BusyRetryDelay.Duration); err != nil {
			return nil, err
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	tm := time.NewTimer(d)
	defer tm.Stop()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-tm.C:
		return nil
	}
}

// storeLastUpgrade records the final outcome of an installation (and
// counts it in zenitdeck_update_installs_total).
func (r *Runner) storeLastUpgrade(serverID uuid.UUID, sum lastUpgrade) {
	switch sum.Status {
	case StatusSucceeded, StatusFailed, StatusCanceled, StatusUnknown:
		r.Metrics.UpdateInstalls.WithLabelValues(sum.Status).Inc()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.Store.SetServerLastUpgrade(ctx, sqlc.SetServerLastUpgradeParams{ServerID: serverID, LastUpgrade: mustJSON(sum)}); err != nil {
		r.Log.Error("store last upgrade", "server_id", serverID, "err", err)
	}
}

// ---------------------------------------------------------------------------
// updates.reboot

// RebootResult is the result of updates.reboot.
type RebootResult struct {
	Rebooted       bool `json:"rebooted"`
	RebootRequired bool `json:"reboot_required"`
}

func (r *Runner) reboot(ctx context.Context, t *task) (any, error) {
	var p RebootPayload
	if err := t.decode(&p); err != nil {
		return nil, err
	}
	if p.ServerID == uuid.Nil {
		return nil, errors.New("server_id missing")
	}
	delay := time.Duration(p.DelaySeconds) * time.Second
	if delay == 0 {
		delay = r.cfg.RebootDelay.Duration
	}
	if delay < agentMinRebootDelay || delay > r.cfg.MaxRebootDelay.Duration {
		return nil, fmt.Errorf("delay must be between %s and %s", agentMinRebootDelay, r.cfg.MaxRebootDelay.Duration)
	}
	if err := r.waitForExclusive(ctx, p.ServerID, t); err != nil {
		return nil, err
	}
	err := r.rebootSequence(ctx, t, p.ServerID, p.RequestedBy, delay)
	if err != nil && isBusy(err) {
		t.out.Log("another package operation is running on the server; retrying later")
		return nil, jobs.RetryAfter(err, r.cfg.BusyRetryDelay.Duration)
	}
	details := map[string]any{"job_id": t.id.String(), "delay_seconds": int(delay / time.Second), "requested_by": p.RequestedBy}
	r.auditJob(ctx, t, "server.reboot.finished", p.ServerID, details, err)
	if err != nil {
		return RebootResult{}, err
	}
	res := RebootResult{Rebooted: true}
	if info := r.refreshAfterChange(ctx, p.ServerID, t); info != nil {
		res.RebootRequired = info.GetRequired()
	}
	t.out.Progress("done", 100)
	return res, nil
}

// waitForExclusive returns a retryable error while another install/reboot job
// of the same server is running.
func (r *Runner) waitForExclusive(ctx context.Context, serverID uuid.UUID, t *task) error {
	recs, err := r.Jobs.List(ctx, jobs.ListFilter{TargetKind: "server", TargetID: serverID.String(),
		States: []jobs.State{jobs.StateRunning}, Limit: 50})
	if err != nil {
		return jobs.Retryable(fmt.Errorf("list running jobs: %w", err))
	}
	for _, rec := range recs {
		if rec.ID != t.id && (rec.Kind == KindInstall || rec.Kind == KindReboot) {
			t.out.Log(fmt.Sprintf("waiting for job %s (%s) on the same server", rec.ID, rec.Kind))
			return jobs.RetryAfter(fmt.Errorf("job %s is running on the same server", rec.ID), r.cfg.BusyRetryDelay.Duration)
		}
	}
	return nil
}

// auditJob records the outcome of a state changing job (actor "system", the
// requesting user in the details).
func (r *Runner) auditJob(ctx context.Context, t *task, action string, serverID uuid.UUID, details map[string]any, err error) {
	e := audit.Entry{Actor: "system", Action: action, TargetKind: "server", TargetID: serverID.String(),
		Details: details, Result: audit.ResultOK}
	if details == nil {
		e.Details = map[string]any{"job_id": t.id.String()}
	}
	if err != nil {
		e.Result, e.Error = audit.ResultError, clean(err.Error(), 500)
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if aerr := r.Audit.Write(actx, e); aerr != nil {
		r.Log.Error("audit job outcome", "action", action, "err", aerr)
	}
}

// ---------------------------------------------------------------------------
// agent calls

// agentError is an error reported by the agent in an ActionResult.
type agentError struct {
	msg      string
	canceled bool
}

func (e *agentError) Error() string {
	if e.canceled {
		return "canceled on the agent"
	}
	return "agent: " + e.msg
}

func isBusy(err error) bool {
	var ae *agentError
	return errors.As(err, &ae) && strings.Contains(strings.ToLower(ae.msg), "busy")
}

// transient marks errors that are worth retrying for idempotent jobs.
func (r *Runner) transient(err error, idempotent bool) error {
	switch {
	case isBusy(err):
		return jobs.RetryAfter(err, r.cfg.BusyRetryDelay.Duration)
	case idempotent && (errors.Is(err, gateway.ErrDisconnected) || errors.Is(err, context.DeadlineExceeded)):
		return jobs.Retryable(err)
	}
	return err
}

// pkg executes a package action and maps the result status to an error.
// onProgress (optional) receives the action's progress messages; it is called
// from a separate goroutine, never after pkg returned.
func (r *Runner) pkg(ctx context.Context, serverID uuid.UUID, requestedBy, auditID string, pa *agentv1.PackageAction,
	timeout time.Duration, onProgress func(*agentv1.ActionProgress)) (*agentv1.ActionResult, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		unsub func()
		wg    sync.WaitGroup
		done  = make(chan struct{})
	)
	res, err := r.Agents.Execute(ctx, gateway.Request{
		AgentID: serverID, RequestedBy: requestedBy, AuditID: auditID,
		Set: func(e *agentv1.ActionEnvelope) {
			e.Action = &agentv1.ActionEnvelope_Packages{Packages: pa}
			if onProgress == nil || r.Progress == nil || unsub != nil {
				return
			}
			var ch <-chan *agentv1.ActionProgress
			ch, unsub = r.Progress.subscribe(e.GetActionId(), serverID, 256)
			wg.Go(func() {
				for {
					select {
					case p := <-ch:
						onProgress(p)
					case <-done:
						for {
							select {
							case p := <-ch:
								onProgress(p)
							default:
								return
							}
						}
					}
				}
			})
		},
	})
	if unsub != nil {
		unsub()
	}
	close(done)
	wg.Wait()
	if err != nil {
		switch {
		case errors.Is(err, gateway.ErrNotConnected):
			return nil, errors.New("server is not connected")
		case errors.Is(err, gateway.ErrDisconnected):
			// Kept matchable: callers decide (retry an idempotent action,
			// wait for the agent after a non-idempotent one).
			return nil, fmt.Errorf("server disconnected before completing the action: %w", err)
		}
		return nil, err
	}
	switch res.GetStatus() {
	case agentv1.ResultStatus_RESULT_STATUS_OK:
		return res, nil
	case agentv1.ResultStatus_RESULT_STATUS_CANCELED:
		return nil, &agentError{msg: "canceled", canceled: true}
	}
	msg := clean(res.GetError(), 1000)
	if msg == "" {
		msg = "action failed"
	}
	return nil, &agentError{msg: msg}
}

// lastLines returns the last n non-empty lines of s.
func lastLines(s string, n int) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}
