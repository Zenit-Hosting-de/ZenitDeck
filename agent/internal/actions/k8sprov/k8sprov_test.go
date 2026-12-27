package k8sprov

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	prov "github.com/zenit-hosting-de/zenitdeck/agent/internal/k8sprov"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

const secret = "K10abc::server:TOPSECRET"

type fakeService struct {
	calls []string
	req   prov.InstallRequest
	err   error
}

func (f *fakeService) Validate(a *agentv1.KubernetesAction) error {
	cfg := prov.DefaultConfig()
	return prov.ValidateAction(&cfg, a)
}

func (f *fakeService) Preflight(context.Context, *agentv1.KubernetesPreflight) (*agentv1.KubernetesPreflightResult, error) {
	f.calls = append(f.calls, "preflight")
	return &agentv1.KubernetesPreflightResult{Passed: true}, f.err
}

func (f *fakeService) Install(_ context.Context, req prov.InstallRequest, progress prov.ProgressFunc) (*agentv1.KubernetesInstallResult, error) {
	f.calls = append(f.calls, "install:"+req.Role)
	f.req = req
	progress("joining with token "+req.Params.Token, 10)
	if f.err != nil {
		return nil, f.err
	}
	return &agentv1.KubernetesInstallResult{Unit: "k3s.service"}, nil
}

func (f *fakeService) Upgrade(context.Context, *agentv1.KubernetesUpgrade, prov.ProgressFunc) (*agentv1.KubernetesInstallResult, error) {
	f.calls = append(f.calls, "upgrade")
	return &agentv1.KubernetesInstallResult{}, f.err
}

func (f *fakeService) Uninstall(context.Context, *agentv1.KubernetesUninstall, prov.ProgressFunc) (*agentv1.KubernetesInstallResult, error) {
	f.calls = append(f.calls, "uninstall")
	return &agentv1.KubernetesInstallResult{}, f.err
}

func (f *fakeService) ServiceControl(context.Context, *agentv1.KubernetesServiceControl) (*agentv1.KubernetesInstallResult, error) {
	f.calls = append(f.calls, "service")
	return &agentv1.KubernetesInstallResult{}, f.err
}

func (f *fakeService) ReadJoinToken(context.Context, *agentv1.KubernetesReadJoinToken) (*agentv1.KubernetesJoinToken, error) {
	f.calls = append(f.calls, "token")
	return &agentv1.KubernetesJoinToken{Token: secret}, f.err
}

func (f *fakeService) NodeStatus(context.Context) (*agentv1.KubernetesNodeStatus, error) {
	f.calls = append(f.calls, "status")
	return &agentv1.KubernetesNodeStatus{Installed: true}, f.err
}

func (f *fakeService) EtcdSnapshot(context.Context, *agentv1.KubernetesEtcdSnapshot, prov.ProgressFunc) (*agentv1.KubernetesEtcdSnapshots, error) {
	f.calls = append(f.calls, "snapshot")
	return &agentv1.KubernetesEtcdSnapshots{CreatedName: "x"}, f.err
}

func (f *fakeService) EtcdSnapshotList(context.Context, *agentv1.KubernetesEtcdSnapshotList) (*agentv1.KubernetesEtcdSnapshots, error) {
	f.calls = append(f.calls, "list")
	return &agentv1.KubernetesEtcdSnapshots{}, f.err
}

func (f *fakeService) EtcdRestore(context.Context, *agentv1.KubernetesEtcdRestore, prov.ProgressFunc) (*agentv1.KubernetesEtcdRestoreResult, error) {
	f.calls = append(f.calls, "restore")
	return &agentv1.KubernetesEtcdRestoreResult{}, f.err
}

func (f *fakeService) ApplyBootstrapManifest(context.Context, *agentv1.KubernetesApplyBootstrapManifest) (*agentv1.KubernetesManifestApplyResult, error) {
	f.calls = append(f.calls, "apply")
	return &agentv1.KubernetesManifestApplyResult{}, f.err
}

func env(a *agentv1.KubernetesAction) *agentv1.ActionEnvelope {
	return &agentv1.ActionEnvelope{ActionId: "a1", Action: &agentv1.ActionEnvelope_Kubernetes{Kubernetes: a}}
}

const k3s = agentv1.KubernetesDistribution_KUBERNETES_DISTRIBUTION_K3S

func TestHandler(t *testing.T) {
	agentOp := &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_InstallAgent{InstallAgent: &agentv1.KubernetesInstallAgent{
		Distribution: k3s, Version: "v1.31.4+k3s1", ServerUrl: "https://10.0.0.1:6443", Token: secret}}}
	tests := []struct {
		name     string
		a        *agentv1.KubernetesAction
		wantCall string
		check    func(t *testing.T, res *agentv1.ActionResult)
	}{
		{"preflight", &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_Preflight{Preflight: &agentv1.KubernetesPreflight{
			Distribution: k3s, Role: agentv1.KubernetesNodeRole_KUBERNETES_NODE_ROLE_SERVER}}}, "preflight",
			func(t *testing.T, res *agentv1.ActionResult) {
				if !res.GetKubernetesPreflight().GetPassed() {
					t.Errorf("res = %v", res)
				}
			}},
		{"install server", &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_InstallServer{InstallServer: &agentv1.KubernetesInstallServer{
			Distribution: k3s, Version: "v1.31.4+k3s1", ClusterInit: true}}}, "install:server",
			func(t *testing.T, res *agentv1.ActionResult) {
				if res.GetKubernetesInstall().GetUnit() != "k3s.service" {
					t.Errorf("res = %v", res)
				}
			}},
		{"install agent", agentOp, "install:agent", nil},
		{"token", &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_ReadJoinToken{ReadJoinToken: &agentv1.KubernetesReadJoinToken{Distribution: k3s}}}, "token",
			func(t *testing.T, res *agentv1.ActionResult) {
				if res.GetKubernetesJoinToken().GetToken() != secret || !ContainsSecret(res) || !(Handler{}).ContainsSecret(res) {
					t.Errorf("res = %v", res)
				}
			}},
		{"status", &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_NodeStatus{NodeStatus: &agentv1.KubernetesNodeStatusRequest{}}}, "status", nil},
		{"snapshot", &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_EtcdSnapshot{EtcdSnapshot: &agentv1.KubernetesEtcdSnapshot{Distribution: k3s, Name: "manual"}}}, "snapshot",
			func(t *testing.T, res *agentv1.ActionResult) {
				if res.GetKubernetesEtcdSnapshots().GetCreatedName() != "x" {
					t.Errorf("res = %v", res)
				}
			}},
		{"list", &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_EtcdSnapshotList{EtcdSnapshotList: &agentv1.KubernetesEtcdSnapshotList{Distribution: k3s}}}, "list", nil},
		{"restore", &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_EtcdRestore{EtcdRestore: &agentv1.KubernetesEtcdRestore{Distribution: k3s,
			Mode: agentv1.KubernetesRestoreMode_KUBERNETES_RESTORE_MODE_REJOIN}}}, "restore", nil},
		{"apply", &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_ApplyBootstrapManifest{ApplyBootstrapManifest: &agentv1.KubernetesApplyBootstrapManifest{
			Distribution: k3s, Yaml: []byte("kind: Namespace")}}}, "apply", nil},
		{"upgrade", &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_Upgrade{Upgrade: &agentv1.KubernetesUpgrade{Distribution: k3s, Version: "v1.32.0+k3s1"}}}, "upgrade", nil},
		{"uninstall", &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_Uninstall{Uninstall: &agentv1.KubernetesUninstall{Distribution: k3s}}}, "uninstall", nil},
		{"service", &agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_ServiceControl{ServiceControl: &agentv1.KubernetesServiceControl{Distribution: k3s,
			Operation: agentv1.KubernetesServiceOperation_KUBERNETES_SERVICE_OPERATION_STOP}}}, "service", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeService{}
			d := actions.NewDispatcher()
			Register(d, f)
			h, ok := d.Lookup("kubernetes")
			if !ok || h.Capability() != config.CapabilityKubernetes {
				t.Fatal("not registered with capability kubernetes")
			}
			e := env(tt.a)
			if err := h.Validate(e); err != nil {
				t.Fatalf("validate: %v", err)
			}
			var progress []string
			res := actions.Execute(context.Background(), &actions.Accepted{Envelope: e, Handler: h},
				func(m string, _ uint32) { progress = append(progress, m) })
			if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_OK {
				t.Fatalf("status = %v %s", res.GetStatus(), res.GetError())
			}
			if len(f.calls) != 1 || f.calls[0] != tt.wantCall {
				t.Errorf("calls = %v", f.calls)
			}
			for _, p := range progress {
				if strings.Contains(p, "TOPSECRET") {
					t.Errorf("progress leaks secret: %q", p)
				}
			}
			if tt.check != nil {
				tt.check(t, res)
			}
		})
	}
	// Policy: denied when the local policy disables kubernetes.
	if (config.Policy{}).Allows(Handler{}.Capability()) {
		t.Error("capability allowed by an empty policy")
	}
}

func TestHandlerRedactsErrors(t *testing.T) {
	f := &fakeService{err: errors.New("k3s failed: invalid token " + secret)}
	h := Handler{Svc: f}
	e := env(&agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_InstallAgent{InstallAgent: &agentv1.KubernetesInstallAgent{
		Distribution: k3s, Version: "v1.31.4+k3s1", ServerUrl: "https://10.0.0.1:6443", Token: secret}}})
	res := actions.Execute(context.Background(), &actions.Accepted{Envelope: e, Handler: h}, nil)
	if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_ERROR || strings.Contains(res.GetError(), "TOPSECRET") ||
		!strings.Contains(res.GetError(), "[REDACTED]") {
		t.Errorf("res = %v", res)
	}
	bad := env(&agentv1.KubernetesAction{Op: &agentv1.KubernetesAction_InstallAgent{InstallAgent: &agentv1.KubernetesInstallAgent{
		Distribution: k3s, Version: "v1.31.4+k3s1", ServerUrl: "http://x", Token: secret}}})
	if err := h.Validate(bad); err == nil || strings.Contains(err.Error(), "TOPSECRET") {
		t.Errorf("validate err = %v", err)
	}
	if err := h.Validate(&agentv1.ActionEnvelope{}); err == nil {
		t.Error("missing action accepted")
	}
}
