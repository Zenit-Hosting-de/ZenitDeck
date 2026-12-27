package k8sapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/kubeproxy"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/rbac"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

type memAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
}

func (m *memAudit) Write(_ context.Context, e audit.Entry) error {
	m.mu.Lock()
	m.entries = append(m.entries, e)
	m.mu.Unlock()
	return nil
}

func (m *memAudit) WriteTx(ctx context.Context, _ pgx.Tx, e audit.Entry) error {
	return m.Write(ctx, e)
}

func (m *memAudit) all() []audit.Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]audit.Entry(nil), m.entries...)
}

type fakeAgents struct {
	mu        sync.Mutex
	connected map[uuid.UUID]bool
	dropped   []uuid.UUID
}

func (f *fakeAgents) IsConnected(id uuid.UUID) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected[id]
}

func (f *fakeAgents) Agent(id uuid.UUID) (tunnel.AgentInfo, bool) {
	if f.IsConnected(id) {
		return tunnel.AgentInfo{ClusterID: id, Version: "1.2.3"}, true
	}
	return tunnel.AgentInfo{}, false
}

func (f *fakeAgents) Disconnect(id uuid.UUID) {
	f.mu.Lock()
	f.dropped = append(f.dropped, id)
	f.mu.Unlock()
}

type fakeRBAC struct {
	mu         sync.Mutex
	reconciled []uuid.UUID
	err        error
}

func (f *fakeRBAC) Reconcile(_ context.Context, id uuid.UUID, _ rbac.Actor) ([]rbac.Change, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reconciled = append(f.reconciled, id)
	return nil, f.err
}

func (f *fakeRBAC) Drift(context.Context, uuid.UUID) ([]rbac.Change, error) {
	return []rbac.Change{{Op: rbac.OpCreate, Kind: "ClusterRoleBinding", Name: "x", Reason: "missing"}}, nil
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func withPrincipal(role auth.Role, mfaAge time.Duration) context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "alice", Role: role,
		MFA: true, MFAAt: time.Now().Add(-mfaAge)})
}

func code(err error) connect.Code {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Code()
	}
	return connect.CodeUnknown
}

func TestPolicyCoversAllProcedures(t *testing.T) {
	pol := Policy()
	sd := apiv1.File_zenitdeck_api_v1_kubernetes_proto.Services().ByName("KubernetesService")
	if sd == nil {
		t.Fatal("service descriptor missing")
	}
	methods := sd.Methods()
	if methods.Len() != len(pol) {
		t.Errorf("policy has %d entries, service %d methods", len(pol), methods.Len())
	}
	for i := 0; i < methods.Len(); i++ {
		proc := "/" + string(sd.FullName()) + "/" + string(methods.Get(i).Name())
		a, ok := pol[proc]
		if !ok {
			t.Errorf("no policy for %s", proc)
			continue
		}
		if a.Public || a.AllowPending || a.MinRole < auth.RoleReadonly {
			t.Errorf("%s: too permissive %+v", proc, a)
		}
	}
	for _, m := range []string{"CreateImport", "DeleteCluster", "SetRoleBinding", "DeleteRoleBinding"} {
		if pol["/zenitdeck.api.v1.KubernetesService/"+m].MinRole != auth.RoleAdmin {
			t.Errorf("%s must require admin", m)
		}
	}
}

func TestModeConversion(t *testing.T) {
	for _, tc := range []struct {
		in   apiv1.K8SAgentMode
		want string
		ok   bool
	}{
		{apiv1.K8SAgentMode_K8S_AGENT_MODE_FULL, "full", true},
		{apiv1.K8SAgentMode_K8S_AGENT_MODE_READONLY, "readonly", true},
		{apiv1.K8SAgentMode_K8S_AGENT_MODE_UNSPECIFIED, "", false},
		{apiv1.K8SAgentMode(99), "", false},
	} {
		got, err := modeFromProto(tc.in)
		if got != tc.want || (err == nil) != tc.ok {
			t.Errorf("modeFromProto(%v) = %q, %v", tc.in, got, err)
		}
		if tc.ok && modeToProto(got) != tc.in {
			t.Errorf("round trip %v", tc.in)
		}
	}
}

// newUnit returns a Service without database for the checks that happen
// before any query.
func newUnit() (*Service, *memAudit) {
	al := &memAudit{}
	return &Service{d: Deps{Audit: al, Agents: &fakeAgents{}, RBAC: &fakeRBAC{}, FreshMFAWindow: 5 * time.Minute,
		PublicURL: "https://deck.example.org", Config: k8sconfig.Default()},
		tokens: kubeproxy.NewTokens(k8sconfig.Default()), log: quietLog(), now: time.Now}, al
}

func TestValidationBeforeDatabase(t *testing.T) {
	cid := uuid.NewString()
	tests := []struct {
		name   string
		ctx    context.Context
		call   func(*Service, context.Context) error
		want   connect.Code
		action string // audited action ("" = read, not audited)
	}{
		{"import without mode", withPrincipal(auth.RoleAdmin, 0), func(s *Service, ctx context.Context) error {
			_, err := s.CreateImport(ctx, connect.NewRequest(&apiv1.CreateK8SImportRequest{Name: "prod"}))
			return err
		}, connect.CodeInvalidArgument, ActionImport},
		{"delete invalid id", withPrincipal(auth.RoleAdmin, 0), func(s *Service, ctx context.Context) error {
			_, err := s.DeleteCluster(ctx, connect.NewRequest(&apiv1.DeleteK8SClusterRequest{Id: "x", ConfirmName: "x"}))
			return err
		}, connect.CodeInvalidArgument, ActionDelete},
		{"binding unknown role", withPrincipal(auth.RoleAdmin, 0), func(s *Service, ctx context.Context) error {
			_, err := s.SetRoleBinding(ctx, connect.NewRequest(&apiv1.SetK8SRoleBindingRequest{ClusterId: cid, SubjectKind: "role", Subject: "root", ClusterRole: "edit"}))
			return err
		}, connect.CodeInvalidArgument, ActionBindingSet},
		{"binding bad cluster role", withPrincipal(auth.RoleAdmin, 0), func(s *Service, ctx context.Context) error {
			_, err := s.SetRoleBinding(ctx, connect.NewRequest(&apiv1.SetK8SRoleBindingRequest{ClusterId: cid, SubjectKind: "role", Subject: "admin", ClusterRole: "a/b"}))
			return err
		}, connect.CodeInvalidArgument, ActionBindingSet},
		{"binding requires admin", withPrincipal(auth.RoleOperator, 0), func(s *Service, ctx context.Context) error {
			_, err := s.SetRoleBinding(ctx, connect.NewRequest(&apiv1.SetK8SRoleBindingRequest{ClusterId: cid, SubjectKind: "role", Subject: "admin", ClusterRole: "edit"}))
			return err
		}, connect.CodePermissionDenied, ActionBindingSet},
		{"binding non-dangerous api token", auth.WithAPIToken(withPrincipal(auth.RoleAdmin, 0), auth.APITokenInfo{ID: uuid.New(), Dangerous: false}), func(s *Service, ctx context.Context) error {
			_, err := s.SetRoleBinding(ctx, connect.NewRequest(&apiv1.SetK8SRoleBindingRequest{ClusterId: cid, SubjectKind: "role", Subject: "admin", ClusterRole: "edit"}))
			return err
		}, connect.CodePermissionDenied, ActionBindingSet},
		{"binding without fresh MFA", withPrincipal(auth.RoleAdmin, time.Hour), func(s *Service, ctx context.Context) error {
			_, err := s.SetRoleBinding(ctx, connect.NewRequest(&apiv1.SetK8SRoleBindingRequest{ClusterId: cid, SubjectKind: "role", Subject: "admin", ClusterRole: "edit"}))
			return err
		}, connect.CodePermissionDenied, ActionBindingSet},
		{"delete binding requires admin", withPrincipal(auth.RoleOperator, 0), func(s *Service, ctx context.Context) error {
			_, err := s.DeleteRoleBinding(ctx, connect.NewRequest(&apiv1.DeleteK8SRoleBindingRequest{Id: cid}))
			return err
		}, connect.CodePermissionDenied, ActionBindingDelete},
		{"delete binding without fresh MFA", withPrincipal(auth.RoleAdmin, time.Hour), func(s *Service, ctx context.Context) error {
			_, err := s.DeleteRoleBinding(ctx, connect.NewRequest(&apiv1.DeleteK8SRoleBindingRequest{Id: cid}))
			return err
		}, connect.CodePermissionDenied, ActionBindingDelete},
		{"delete binding non-dangerous api token", auth.WithAPIToken(withPrincipal(auth.RoleAdmin, 0), auth.APITokenInfo{ID: uuid.New(), Dangerous: false}), func(s *Service, ctx context.Context) error {
			_, err := s.DeleteRoleBinding(ctx, connect.NewRequest(&apiv1.DeleteK8SRoleBindingRequest{Id: cid}))
			return err
		}, connect.CodePermissionDenied, ActionBindingDelete},
		{"kubeconfig ttl too long", withPrincipal(auth.RoleReadonly, 0), func(s *Service, ctx context.Context) error {
			_, err := s.CreateKubeconfig(ctx, connect.NewRequest(&apiv1.CreateKubeconfigRequest{ClusterId: cid, TtlSeconds: 365 * 24 * 3600}))
			return err
		}, connect.CodeInvalidArgument, ActionKubeconfig},
		{"kubeconfig unmappable username", auth.WithPrincipal(context.Background(), auth.Principal{UserID: uuid.New(), Username: "a:b", Role: auth.RoleAdmin, MFA: true}),
			func(s *Service, ctx context.Context) error {
				_, err := s.CreateKubeconfig(ctx, connect.NewRequest(&apiv1.CreateKubeconfigRequest{ClusterId: cid}))
				return err
			}, connect.CodeFailedPrecondition, ActionKubeconfig},
		{"import without fresh MFA", withPrincipal(auth.RoleAdmin, time.Hour), func(s *Service, ctx context.Context) error {
			_, err := s.CreateImport(ctx, connect.NewRequest(&apiv1.CreateK8SImportRequest{Name: "prod", Mode: apiv1.K8SAgentMode_K8S_AGENT_MODE_FULL}))
			return err
		}, connect.CodePermissionDenied, ActionImport},
		{"kubeconfig without fresh MFA", withPrincipal(auth.RoleOperator, time.Hour), func(s *Service, ctx context.Context) error {
			_, err := s.CreateKubeconfig(ctx, connect.NewRequest(&apiv1.CreateKubeconfigRequest{ClusterId: cid}))
			return err
		}, connect.CodePermissionDenied, ActionKubeconfig},
		{"all users needs admin", withPrincipal(auth.RoleOperator, 0), func(s *Service, ctx context.Context) error {
			_, err := s.ListKubeconfigTokens(ctx, connect.NewRequest(&apiv1.ListKubeconfigTokensRequest{AllUsers: true}))
			return err
		}, connect.CodePermissionDenied, ""},
		{"link invalid server", withPrincipal(auth.RoleOperator, 0), func(s *Service, ctx context.Context) error {
			_, err := s.ConfirmNodeLink(ctx, connect.NewRequest(&apiv1.ConfirmK8SNodeLinkRequest{ClusterId: cid, ServerId: "nope", NodeName: "n1"}))
			return err
		}, connect.CodeInvalidArgument, ActionNodeLink},
		{"link agent offline", withPrincipal(auth.RoleOperator, 0), func(s *Service, ctx context.Context) error {
			_, err := s.ConfirmNodeLink(ctx, connect.NewRequest(&apiv1.ConfirmK8SNodeLinkRequest{ClusterId: cid, ServerId: uuid.NewString(), NodeName: "n1"}))
			return err
		}, connect.CodeFailedPrecondition, ActionNodeLink},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, al := newUnit()
			err := tc.call(s, tc.ctx)
			if code(err) != tc.want {
				t.Fatalf("code %v, want %v (%v)", code(err), tc.want, err)
			}
			en := al.all()
			if tc.action == "" {
				if len(en) != 0 {
					t.Fatalf("unexpected audit %+v", en)
				}
				return
			}
			if len(en) != 1 || en[0].Action != tc.action || en[0].Result != audit.ResultDenied || en[0].Actor == "" {
				t.Fatalf("audit %+v", en)
			}
		})
	}
}
