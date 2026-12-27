package helmapi

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"helm.sh/helm/v3/pkg/release"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/helm"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func statusProto(s release.Status) apiv1.HelmReleaseStatus {
	switch s {
	case release.StatusDeployed:
		return apiv1.HelmReleaseStatus_HELM_RELEASE_STATUS_DEPLOYED
	case release.StatusFailed:
		return apiv1.HelmReleaseStatus_HELM_RELEASE_STATUS_FAILED
	case release.StatusUninstalled:
		return apiv1.HelmReleaseStatus_HELM_RELEASE_STATUS_UNINSTALLED
	case release.StatusSuperseded:
		return apiv1.HelmReleaseStatus_HELM_RELEASE_STATUS_SUPERSEDED
	case release.StatusUninstalling:
		return apiv1.HelmReleaseStatus_HELM_RELEASE_STATUS_UNINSTALLING
	case release.StatusPendingInstall:
		return apiv1.HelmReleaseStatus_HELM_RELEASE_STATUS_PENDING_INSTALL
	case release.StatusPendingUpgrade:
		return apiv1.HelmReleaseStatus_HELM_RELEASE_STATUS_PENDING_UPGRADE
	case release.StatusPendingRollback:
		return apiv1.HelmReleaseStatus_HELM_RELEASE_STATUS_PENDING_ROLLBACK
	case release.StatusUnknown:
		return apiv1.HelmReleaseStatus_HELM_RELEASE_STATUS_UNKNOWN
	}
	return apiv1.HelmReleaseStatus_HELM_RELEASE_STATUS_UNSPECIFIED
}

func chartInfo(r *release.Release) (name, version, appVersion string) {
	if r.Chart != nil && r.Chart.Metadata != nil {
		return r.Chart.Metadata.Name, r.Chart.Metadata.Version, r.Chart.Metadata.AppVersion
	}
	return "", "", ""
}

func releaseProto(r *release.Release) *apiv1.HelmRelease {
	out := &apiv1.HelmRelease{Name: r.Name, Namespace: r.Namespace, Revision: uint32(max(r.Version, 0))} //nolint:gosec // non-negative
	out.Chart, out.ChartVersion, out.AppVersion = chartInfo(r)
	if r.Info != nil {
		out.Status = statusProto(r.Info.Status)
		out.FirstDeployedAt, out.LastDeployedAt = ts(r.Info.FirstDeployed.Time), ts(r.Info.LastDeployed.Time)
		out.Description = r.Info.Description
	}
	return out
}

func revisionProto(r *release.Release) *apiv1.HelmReleaseRevision {
	out := &apiv1.HelmReleaseRevision{Revision: uint32(max(r.Version, 0))} //nolint:gosec // non-negative
	out.Chart, out.ChartVersion, out.AppVersion = chartInfo(r)
	if r.Info != nil {
		out.Status, out.UpdatedAt, out.Description = statusProto(r.Info.Status), ts(r.Info.LastDeployed.Time), r.Info.Description
	}
	return out
}

// ListReleases implements HelmServiceHandler.
func (s *Service) ListReleases(ctx context.Context, req *connect.Request[apiv1.ListHelmReleasesRequest]) (*connect.Response[apiv1.ListHelmReleasesResponse], error) {
	c, err := s.cluster(ctx, req.Msg.GetClusterId(), false)
	if err != nil {
		return nil, err
	}
	rels, truncated, err := s.d.Helm.Releases.List(ctx, c.ID, req.Msg.GetNamespace(), helmUser(ctx), req.Msg.GetAllStates())
	if err != nil {
		return nil, s.toConnect("list releases", err)
	}
	out := &apiv1.ListHelmReleasesResponse{Truncated: truncated}
	for _, r := range rels {
		out.Releases = append(out.Releases, releaseProto(r))
	}
	return connect.NewResponse(out), nil
}

func target(clusterID uuid.UUID, namespace, name string) (helm.Target, error) {
	t := helm.Target{ClusterID: clusterID, Namespace: namespace, Release: name}
	if err := t.Validate(); err != nil {
		return t, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return t, nil
}

// GetRelease implements HelmServiceHandler.
func (s *Service) GetRelease(ctx context.Context, req *connect.Request[apiv1.GetHelmReleaseRequest]) (*connect.Response[apiv1.GetHelmReleaseResponse], error) {
	m := req.Msg
	withValues := m.GetIncludeValues()
	entry := actorEntry(ctx, ActionValuesRead, helm.TargetRelease, m.GetClusterId()+"/"+m.GetNamespace()+"/"+m.GetName())
	failValues := func(err error) error {
		if withValues {
			return s.fail(ctx, entry, err)
		}
		return err
	}
	if withValues {
		p := principal(ctx)
		if p.Role < auth.RoleAdmin {
			return nil, failValues(connect.NewError(connect.CodePermissionDenied, errors.New("reading release values requires the admin role")))
		}
		if tok, ok := auth.APITokenFrom(ctx); ok && !tok.Dangerous {
			return nil, failValues(auth.FreshMFAError())
		}
		if !p.FreshMFA(s.now(), s.freshMFAWindow) {
			return nil, failValues(auth.FreshMFAError())
		}
	}
	c, err := s.cluster(ctx, m.GetClusterId(), false)
	if err != nil {
		return nil, failValues(err)
	}
	t, err := target(c.ID, m.GetNamespace(), m.GetName())
	if err != nil {
		return nil, failValues(err)
	}
	if m.GetRevision() > 1<<30 {
		return nil, failValues(invalid("invalid revision"))
	}
	rel, hist, err := s.d.Helm.Releases.Get(ctx, t, int(m.GetRevision()), helmUser(ctx))
	if err != nil {
		return nil, failValues(s.toConnect("get release", err))
	}
	cfg := s.d.Helm.Config()
	out := &apiv1.GetHelmReleaseResponse{Release: releaseProto(rel), RepositoryId: rel.Labels[helm.RepositoryLabel]}
	if _, err := uuid.Parse(out.RepositoryId); err != nil {
		out.RepositoryId = ""
	}
	out.Manifest, out.ManifestTruncated = helm.ClipText(helm.RedactManifest(rel.Manifest), cfg.MaxManifestBytes)
	if rel.Info != nil {
		out.Notes, _ = helm.ClipText(rel.Info.Notes, cfg.MaxTextBytes)
	}
	for _, h := range hist {
		out.History = append(out.History, revisionProto(h))
	}
	out.ValuesKeys, _ = helm.KeyPaths(rel.Config, helm.MaxAuditKeys)
	if withValues {
		if err := s.attachReleaseValues(ctx, entry, rel, cfg, out); err != nil {
			return nil, err
		}
	}
	return connect.NewResponse(out), nil
}

func (s *Service) attachReleaseValues(ctx context.Context, entry audit.Entry, rel *release.Release, cfg helm.Config, out *apiv1.GetHelmReleaseResponse) error {
	v, err := helm.ValuesYAML(rel)
	if err != nil {
		return s.fail(ctx, entry, s.toConnect("encode values", err))
	}
	if len(v) > cfg.MaxValuesBytes*2 {
		return s.fail(ctx, entry, connect.NewError(connect.CodeResourceExhausted, errors.New("values are too large")))
	}
	entry.Details["revision"] = rel.Version
	if err := s.writeAuditErr(ctx, entry); err != nil {
		return connect.NewError(connect.CodeInternal, errors.New("audit failed"))
	}
	out.ValuesYaml = v
	return nil
}

// --- plans -----------------------------------------------------------------------

// planInputs validates the common parts of plans and applies.
type planArgs struct {
	target helm.Target
	ref    helm.ChartRef
	vals   helm.Values
}

func (s *Service) planArgs(ctx context.Context, clusterID, namespace, name string, ref *apiv1.HelmChartRef, values string) (planArgs, error) {
	c, err := s.cluster(ctx, clusterID, true)
	if err != nil {
		return planArgs{}, err
	}
	t, err := target(c.ID, namespace, name)
	if err != nil {
		return planArgs{}, err
	}
	r, err := chartRef(ref)
	if err != nil {
		return planArgs{}, err
	}
	vals, err := helm.ParseValues(values, s.d.Helm.Config().MaxValuesBytes)
	if err != nil {
		return planArgs{}, s.toConnect("parse values", err)
	}
	return planArgs{target: t, ref: r, vals: vals}, nil
}

func (s *Service) planProto(p *helm.Plan, lc *helm.LoadedChart) *apiv1.HelmPlan {
	out := &apiv1.HelmPlan{
		PlanDigest: p.Digest, ChartVersion: lc.Version, ChartDigest: lc.Digest,
		CurrentRevision: uint32(max(p.Input.CurrentRevision, 0)), UnchangedCount: uint32(max(p.Unchanged, 0)), //nolint:gosec // non-negative
		Manifest: p.Manifest, ManifestTruncated: p.ManifestTruncated, Notes: p.Notes, Warnings: p.Warnings,
		ValuesSha256: p.Input.ValuesSHA256,
	}
	for _, c := range p.Changes {
		a := apiv1.HelmChangeAction_HELM_CHANGE_ACTION_UNSPECIFIED
		switch c.Action {
		case helm.ChangeCreate:
			a = apiv1.HelmChangeAction_HELM_CHANGE_ACTION_CREATE
		case helm.ChangeUpdate:
			a = apiv1.HelmChangeAction_HELM_CHANGE_ACTION_UPDATE
		case helm.ChangeDelete:
			a = apiv1.HelmChangeAction_HELM_CHANGE_ACTION_DELETE
		}
		out.Changes = append(out.Changes, &apiv1.HelmResourceChange{Action: a, ApiVersion: c.APIVersion, Kind: c.Kind,
			Namespace: c.Namespace, Name: c.Name, Diff: c.Diff, DiffTruncated: c.DiffTruncated})
	}
	return out
}

func (s *Service) planCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, s.d.Helm.Config().PlanTimeout.Duration)
}

// PlanInstall implements HelmServiceHandler.
func (s *Service) PlanInstall(ctx context.Context, req *connect.Request[apiv1.PlanHelmInstallRequest]) (*connect.Response[apiv1.HelmPlan], error) {
	m := req.Msg
	a, err := s.planArgs(ctx, m.GetClusterId(), m.GetNamespace(), m.GetReleaseName(), m.GetChart(), m.GetValuesYaml())
	if err != nil {
		return nil, err
	}
	ctx, cancel := s.planCtx(ctx)
	defer cancel()
	lc, err := s.loadChart(ctx, a.ref)
	if err != nil {
		return nil, err
	}
	p, err := s.d.Helm.Releases.PlanInstall(ctx, helm.InstallRequest{Target: a.target, CreateNamespace: m.GetCreateNamespace()}, lc, a.vals, helmUser(ctx))
	if err != nil {
		return nil, s.toConnect("plan install", err)
	}
	return connect.NewResponse(s.planProto(p, lc)), nil
}

// PlanUpgrade implements HelmServiceHandler.
func (s *Service) PlanUpgrade(ctx context.Context, req *connect.Request[apiv1.PlanHelmUpgradeRequest]) (*connect.Response[apiv1.HelmPlan], error) {
	m := req.Msg
	a, err := s.planArgs(ctx, m.GetClusterId(), m.GetNamespace(), m.GetReleaseName(), m.GetChart(), m.GetValuesYaml())
	if err != nil {
		return nil, err
	}
	ctx, cancel := s.planCtx(ctx)
	defer cancel()
	lc, err := s.loadChart(ctx, a.ref)
	if err != nil {
		return nil, err
	}
	p, err := s.d.Helm.Releases.PlanUpgrade(ctx, helm.UpgradeRequest{Target: a.target}, lc, a.vals, helmUser(ctx))
	if err != nil {
		return nil, s.toConnect("plan upgrade", err)
	}
	return connect.NewResponse(s.planProto(p, lc)), nil
}

// --- apply -----------------------------------------------------------------------

func applyOptions(o *apiv1.HelmApplyOptions) helm.OpPayload {
	return helm.OpPayload{Wait: o.GetWait(), Atomic: o.GetAtomic(), TimeoutSeconds: int(min(o.GetTimeoutSeconds(), 1<<30))}
}

// checkOptions validates the options against the configuration.
func (s *Service) checkOptions(p helm.OpPayload) error {
	_, err := helm.ApplyOptions{Wait: p.Wait, Atomic: p.Atomic, Timeout: time.Duration(p.TimeoutSeconds) * time.Second}.Normalize(s.d.Helm.Config())
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	return nil
}

func releaseEntry(ctx context.Context, action, clusterID, namespace, name string) audit.Entry {
	e := actorEntry(ctx, action, helm.TargetRelease, clusterID+"/"+namespace+"/"+name)
	e.Details["cluster_id"], e.Details["namespace"], e.Details["release"] = clusterID, namespace, name
	return e
}

// enqueue enqueues an operation with its audit entry in one transaction.
func (s *Service) enqueue(ctx context.Context, entry audit.Entry, p helm.OpPayload, vals *helm.Values) (string, error) {
	var jobID string
	err := s.inTx(ctx, func(tx pgx.Tx, _ *sqlc.Queries) error {
		rec, err := s.d.Helm.EnqueueOperation(ctx, tx, s.d.Jobs, p, vals, s.jobOpts(ctx))
		if err != nil {
			return err
		}
		jobID = rec.ID.String()
		e := entry
		e.Details["job_id"] = jobID
		return s.d.Audit.WriteTx(ctx, tx, e)
	})
	if err != nil {
		return "", s.fail(ctx, entry, s.toConnect("enqueue helm job", err))
	}
	return jobID, nil
}

func (s *Service) apply(ctx context.Context, op helm.Op, action string, pl *apiv1.PlanHelmInstallRequest, up *apiv1.PlanHelmUpgradeRequest,
	digest string, o *apiv1.HelmApplyOptions) (*connect.Response[apiv1.HelmJobResponse], error) {
	var clusterID, namespace, name, values string
	var ref *apiv1.HelmChartRef
	createNS := false
	if op == helm.OpInstall {
		clusterID, namespace, name, ref, values, createNS = pl.GetClusterId(), pl.GetNamespace(), pl.GetReleaseName(), pl.GetChart(), pl.GetValuesYaml(), pl.GetCreateNamespace()
	} else {
		clusterID, namespace, name, ref, values = up.GetClusterId(), up.GetNamespace(), up.GetReleaseName(), up.GetChart(), up.GetValuesYaml()
	}
	entry := releaseEntry(ctx, action, clusterID, namespace, name)
	entry.Details["chart"], entry.Details["version"], entry.Details["repository_id"] = ref.GetChart(), ref.GetVersion(), ref.GetRepositoryId()
	entry.Details["plan_digest"] = digest
	if pl == nil && up == nil {
		return nil, s.fail(ctx, entry, invalid("plan is required"))
	}
	a, err := s.planArgs(ctx, clusterID, namespace, name, ref, values)
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	for k, v := range a.vals.AuditDetails() {
		entry.Details[k] = v
	}
	if len(digest) != 64 {
		return nil, s.fail(ctx, entry, invalid("plan_digest is required: plan first"))
	}
	if a.ref.Version == "" {
		return nil, s.fail(ctx, entry, invalid("an exact chart version is required (use the version of the plan)"))
	}
	p := applyOptions(o)
	p.Op, p.Target, p.User, p.Chart, p.PlanDigest, p.CreateNamespace = op, a.target, helmUser(ctx), &a.ref, digest, createNS
	entry.Details["wait"], entry.Details["atomic"], entry.Details["timeout_seconds"] = p.Wait, p.Atomic, p.TimeoutSeconds
	if err := s.checkOptions(p); err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	jobID, err := s.enqueue(ctx, entry, p, &a.vals)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.HelmJobResponse{JobId: jobID}), nil
}

// InstallRelease implements HelmServiceHandler.
func (s *Service) InstallRelease(ctx context.Context, req *connect.Request[apiv1.InstallHelmReleaseRequest]) (*connect.Response[apiv1.HelmJobResponse], error) {
	if req.Msg.GetPlan() == nil {
		return nil, s.fail(ctx, actorEntry(ctx, ActionInstall, helm.TargetRelease, ""), invalid("plan is required"))
	}
	return s.apply(ctx, helm.OpInstall, ActionInstall, req.Msg.GetPlan(), nil, req.Msg.GetPlanDigest(), req.Msg.GetOptions())
}

// UpgradeRelease implements HelmServiceHandler.
func (s *Service) UpgradeRelease(ctx context.Context, req *connect.Request[apiv1.UpgradeHelmReleaseRequest]) (*connect.Response[apiv1.HelmJobResponse], error) {
	if req.Msg.GetPlan() == nil {
		return nil, s.fail(ctx, actorEntry(ctx, ActionUpgrade, helm.TargetRelease, ""), invalid("plan is required"))
	}
	return s.apply(ctx, helm.OpUpgrade, ActionUpgrade, nil, req.Msg.GetPlan(), req.Msg.GetPlanDigest(), req.Msg.GetOptions())
}

// RollbackRelease implements HelmServiceHandler.
func (s *Service) RollbackRelease(ctx context.Context, req *connect.Request[apiv1.RollbackHelmReleaseRequest]) (*connect.Response[apiv1.HelmJobResponse], error) {
	m := req.Msg
	entry := releaseEntry(ctx, ActionRollback, m.GetClusterId(), m.GetNamespace(), m.GetName())
	entry.Details["to_revision"] = m.GetRevision()
	c, err := s.cluster(ctx, m.GetClusterId(), true)
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	t, err := target(c.ID, m.GetNamespace(), m.GetName())
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	if m.GetRevision() < 1 || m.GetRevision() > 1<<30 {
		return nil, s.fail(ctx, entry, invalid("revision must be at least 1"))
	}
	p := applyOptions(m.GetOptions())
	p.Op, p.Target, p.User, p.Revision = helm.OpRollback, t, helmUser(ctx), int(m.GetRevision())
	entry.Details["wait"], entry.Details["timeout_seconds"] = p.Wait, p.TimeoutSeconds
	if err := s.checkOptions(p); err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	jobID, err := s.enqueue(ctx, entry, p, nil)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.HelmJobResponse{JobId: jobID}), nil
}

// UninstallRelease implements HelmServiceHandler.
func (s *Service) UninstallRelease(ctx context.Context, req *connect.Request[apiv1.UninstallHelmReleaseRequest]) (*connect.Response[apiv1.HelmJobResponse], error) {
	m := req.Msg
	entry := releaseEntry(ctx, ActionUninstall, m.GetClusterId(), m.GetNamespace(), m.GetName())
	entry.Details["keep_history"] = m.GetKeepHistory()
	c, err := s.cluster(ctx, m.GetClusterId(), true)
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	t, err := target(c.ID, m.GetNamespace(), m.GetName())
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	if m.GetConfirmName() != t.Release {
		return nil, s.fail(ctx, entry, invalid("confirm_name does not match the release name"))
	}
	p := helm.OpPayload{Op: helm.OpUninstall, Target: t, User: helmUser(ctx), KeepHistory: m.GetKeepHistory(),
		TimeoutSeconds: int(min(m.GetTimeoutSeconds(), 1<<30))}
	if err := s.checkOptions(p); err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	jobID, err := s.enqueue(ctx, entry, p, nil)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.HelmJobResponse{JobId: jobID}), nil
}
