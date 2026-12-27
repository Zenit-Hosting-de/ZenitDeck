// Package k8sprov implements the action handler for the "kubernetes" field of
// ActionEnvelope.action (Phase 2 step 2): k3s/RKE2 preflight, install, join,
// upgrade, uninstall, join token, node status, etcd snapshots/restore and
// the bootstrap manifest. It requires the local policy capability
// "kubernetes" and delegates to *k8sprov.Manager (agent/internal/k8sprov).
//
// Secrets of the action (join token, S3 secret key) are removed from every
// error and progress message before they leave the handler.
package k8sprov

import (
	"context"
	"errors"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	prov "github.com/zenit-hosting-de/zenitdeck/agent/internal/k8sprov"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Service is implemented by *k8sprov.Manager.
type Service interface {
	Validate(a *agentv1.KubernetesAction) error
	Preflight(ctx context.Context, op *agentv1.KubernetesPreflight) (*agentv1.KubernetesPreflightResult, error)
	Install(ctx context.Context, req prov.InstallRequest, progress prov.ProgressFunc) (*agentv1.KubernetesInstallResult, error)
	Upgrade(ctx context.Context, op *agentv1.KubernetesUpgrade, progress prov.ProgressFunc) (*agentv1.KubernetesInstallResult, error)
	Uninstall(ctx context.Context, op *agentv1.KubernetesUninstall, progress prov.ProgressFunc) (*agentv1.KubernetesInstallResult, error)
	ServiceControl(ctx context.Context, op *agentv1.KubernetesServiceControl) (*agentv1.KubernetesInstallResult, error)
	ReadJoinToken(ctx context.Context, op *agentv1.KubernetesReadJoinToken) (*agentv1.KubernetesJoinToken, error)
	NodeStatus(ctx context.Context) (*agentv1.KubernetesNodeStatus, error)
	EtcdSnapshot(ctx context.Context, op *agentv1.KubernetesEtcdSnapshot, progress prov.ProgressFunc) (*agentv1.KubernetesEtcdSnapshots, error)
	EtcdSnapshotList(ctx context.Context, op *agentv1.KubernetesEtcdSnapshotList) (*agentv1.KubernetesEtcdSnapshots, error)
	EtcdRestore(ctx context.Context, op *agentv1.KubernetesEtcdRestore, progress prov.ProgressFunc) (*agentv1.KubernetesEtcdRestoreResult, error)
	ApplyBootstrapManifest(ctx context.Context, op *agentv1.KubernetesApplyBootstrapManifest) (*agentv1.KubernetesManifestApplyResult, error)
}

// Register adds the kubernetes handler to d.
func Register(d *actions.Dispatcher, svc Service) {
	d.Register("kubernetes", Handler{Svc: svc})
}

// Handler handles KubernetesAction.
type Handler struct {
	Svc Service
}

// Capability implements actions.Handler.
func (Handler) Capability() config.Capability { return config.CapabilityKubernetes }

// Validate implements actions.Handler.
func (h Handler) Validate(env *agentv1.ActionEnvelope) error {
	a := env.GetKubernetes()
	if a == nil {
		return errors.New("kubernetes action missing")
	}
	if err := h.Svc.Validate(a); err != nil {
		return errors.New(prov.Redact(err.Error(), prov.Secrets(a)))
	}
	return nil
}

// Execute implements actions.Handler.
func (h Handler) Execute(ctx context.Context, env *agentv1.ActionEnvelope, progress actions.ProgressFunc) (*agentv1.ActionResult, error) {
	a := env.GetKubernetes()
	secrets := prov.Secrets(a)
	pf := func(msg string, pct uint32) {
		if progress != nil {
			progress(prov.Redact(msg, secrets), pct)
		}
	}
	res, err := h.execute(ctx, a, pf)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New(prov.Redact(err.Error(), secrets))
	}
	return res, nil
}

func (h Handler) execute(ctx context.Context, a *agentv1.KubernetesAction, pf prov.ProgressFunc) (*agentv1.ActionResult, error) {
	install := func(r *agentv1.KubernetesInstallResult, err error) (*agentv1.ActionResult, error) {
		if err != nil {
			return nil, err
		}
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_KubernetesInstall{KubernetesInstall: r}}, nil
	}
	snapshots := func(r *agentv1.KubernetesEtcdSnapshots, err error) (*agentv1.ActionResult, error) {
		if err != nil {
			return nil, err
		}
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_KubernetesEtcdSnapshots{KubernetesEtcdSnapshots: r}}, nil
	}
	switch op := a.GetOp().(type) {
	case *agentv1.KubernetesAction_Preflight:
		r, err := h.Svc.Preflight(ctx, op.Preflight)
		if err != nil {
			return nil, err
		}
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_KubernetesPreflight{KubernetesPreflight: r}}, nil
	case *agentv1.KubernetesAction_InstallServer:
		in := op.InstallServer
		return install(h.Svc.Install(ctx, prov.InstallRequest{
			Distro: distro(in.GetDistribution()), Role: prov.RoleServer, Version: in.GetVersion(), Airgap: in.GetAirgapImages(),
			Params: prov.NodeParams{ClusterInit: in.GetClusterInit(), ServerURL: in.GetServerUrl(), Token: in.GetToken(), Config: in.GetConfig()},
		}, pf))
	case *agentv1.KubernetesAction_InstallAgent:
		in := op.InstallAgent
		return install(h.Svc.Install(ctx, prov.InstallRequest{
			Distro: distro(in.GetDistribution()), Role: prov.RoleAgent, Version: in.GetVersion(), Airgap: in.GetAirgapImages(),
			Params: prov.NodeParams{ServerURL: in.GetServerUrl(), Token: in.GetToken(), Config: in.GetConfig()},
		}, pf))
	case *agentv1.KubernetesAction_Upgrade:
		return install(h.Svc.Upgrade(ctx, op.Upgrade, pf))
	case *agentv1.KubernetesAction_Uninstall:
		return install(h.Svc.Uninstall(ctx, op.Uninstall, pf))
	case *agentv1.KubernetesAction_ServiceControl:
		return install(h.Svc.ServiceControl(ctx, op.ServiceControl))
	case *agentv1.KubernetesAction_ReadJoinToken:
		r, err := h.Svc.ReadJoinToken(ctx, op.ReadJoinToken)
		if err != nil {
			return nil, err
		}
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_KubernetesJoinToken{KubernetesJoinToken: r}}, nil
	case *agentv1.KubernetesAction_NodeStatus:
		r, err := h.Svc.NodeStatus(ctx)
		if err != nil {
			return nil, err
		}
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_KubernetesNodeStatus{KubernetesNodeStatus: r}}, nil
	case *agentv1.KubernetesAction_EtcdSnapshot:
		return snapshots(h.Svc.EtcdSnapshot(ctx, op.EtcdSnapshot, pf))
	case *agentv1.KubernetesAction_EtcdSnapshotList:
		return snapshots(h.Svc.EtcdSnapshotList(ctx, op.EtcdSnapshotList))
	case *agentv1.KubernetesAction_EtcdRestore:
		r, err := h.Svc.EtcdRestore(ctx, op.EtcdRestore, pf)
		if err != nil {
			return nil, err
		}
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_KubernetesEtcdRestore{KubernetesEtcdRestore: r}}, nil
	case *agentv1.KubernetesAction_ApplyBootstrapManifest:
		r, err := h.Svc.ApplyBootstrapManifest(ctx, op.ApplyBootstrapManifest)
		if err != nil {
			return nil, err
		}
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_KubernetesManifest{KubernetesManifest: r}}, nil
	}
	return nil, errors.New("kubernetes action without operation")
}

func distro(d agentv1.KubernetesDistribution) string {
	switch d {
	case agentv1.KubernetesDistribution_KUBERNETES_DISTRIBUTION_K3S:
		return prov.DistroK3s
	case agentv1.KubernetesDistribution_KUBERNETES_DISTRIBUTION_RKE2:
		return prov.DistroRKE2
	}
	return ""
}

// ContainsSecret reports whether res carries a secret (the join token) that
// must never be logged or persisted in plain text (including the outbox).
func (Handler) ContainsSecret(res *agentv1.ActionResult) bool {
	return ContainsSecret(res)
}

// ContainsSecret reports whether res carries a secret (the join token);
// callers that log or persist results in plain text must drop it instead of
// storing it (secret results are never written to the outbox).
func ContainsSecret(res *agentv1.ActionResult) bool {
	return res.GetKubernetesJoinToken().GetToken() != ""
}
