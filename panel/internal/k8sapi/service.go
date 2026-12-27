// Package k8sapi implements the Connect handlers of KubernetesService
// (proto/zenitdeck/api/v1/kubernetes.proto) on top of panel/internal/k8s.
//
// Access (Policy, SECURITY.md 4.5/4.6):
//   - reads (ListClusters, GetCluster, ListRoleBindings): readonly
//   - CreateKubeconfig, ListKubeconfigTokens, RevokeKubeconfigToken: readonly
//     for the caller's own tokens; all_users and other users' tokens: admin
//   - ConfirmNodeLink, UnlinkNode: operator
//   - CreateImport, SetRoleBinding, DeleteRoleBinding: admin (an import in
//     mode full and role bindings are cluster-admin equivalent);
//     SetRoleBinding and DeleteRoleBinding additionally need a fresh second factor
//   - DeleteCluster: admin + confirm_name + fresh second factor
//
// Every state-changing call is audited with its result (denied/error
// included).
package k8sapi

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/clusters"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/importer"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/kubeproxy"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/rbac"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// Policy returns the access policy of KubernetesService (merge into
// api.Policy()).
func Policy() map[string]auth.Access {
	ro, op, ad := auth.Access{MinRole: auth.RoleReadonly}, auth.Access{MinRole: auth.RoleOperator}, auth.Access{MinRole: auth.RoleAdmin}
	return map[string]auth.Access{
		apiv1connect.KubernetesServiceListClustersProcedure:          ro,
		apiv1connect.KubernetesServiceGetClusterProcedure:            ro,
		apiv1connect.KubernetesServiceCreateImportProcedure:          ad,
		apiv1connect.KubernetesServiceDeleteClusterProcedure:         ad,
		apiv1connect.KubernetesServiceCreateKubeconfigProcedure:      ro,
		apiv1connect.KubernetesServiceListKubeconfigTokensProcedure:  ro,
		apiv1connect.KubernetesServiceRevokeKubeconfigTokenProcedure: ro,
		apiv1connect.KubernetesServiceListRoleBindingsProcedure:      ro,
		apiv1connect.KubernetesServiceSetRoleBindingProcedure:        ad,
		apiv1connect.KubernetesServiceDeleteRoleBindingProcedure:     ad,
		apiv1connect.KubernetesServiceConfirmNodeLinkProcedure:       op,
		apiv1connect.KubernetesServiceUnlinkNodeProcedure:            op,
	}
}

// Audit actions.
const (
	ActionImport          = "k8s.cluster.import"
	ActionDelete          = "k8s.cluster.delete"
	ActionKubeconfig      = "k8s.kubeconfig.create"
	ActionRevokeToken     = "k8s.kubeconfig.revoke" //nolint:gosec // G101: audit action, not a credential
	ActionBindingSet      = "k8s.rbac.binding_set"
	ActionBindingDelete   = "k8s.rbac.binding_delete"
	ActionNodeLink        = "k8s.node.link"
	ActionNodeUnlink      = "k8s.node.unlink"
	targetCluster         = "k8s_cluster"
	targetKubeconfigToken = "kubeconfig_token" //nolint:gosec // G101: audit target kind, not a credential
	targetRoleBinding     = "k8s_role_binding"
	targetServer          = "server"
)

// Auditor writes audit entries (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
	WriteTx(ctx context.Context, tx pgx.Tx, e audit.Entry) error
}

// Importer creates imports (*importer.Service).
type Importer interface {
	CreateImport(ctx context.Context, q *sqlc.Queries, r importer.Request) (importer.Import, error)
}

// RBAC reconciles managed bindings (*rbac.Service).
type RBAC interface {
	Reconcile(ctx context.Context, clusterID uuid.UUID, actor rbac.Actor) ([]rbac.Change, error)
	Drift(ctx context.Context, clusterID uuid.UUID) ([]rbac.Change, error)
}

// Agents reports and ends cluster agent connections (*tunnel.Gateway).
type Agents interface {
	IsConnected(clusterID uuid.UUID) bool
	Agent(clusterID uuid.UUID) (tunnel.AgentInfo, bool)
	Disconnect(clusterID uuid.UUID)
}

// Deps are the collaborators.
type Deps struct {
	Pool     *pgxpool.Pool
	Audit    Auditor
	Log      *slog.Logger
	Importer Importer
	Clusters *clusters.Service
	RBAC     RBAC
	Agents   Agents
	// PublicURL is the panel's public_url (kubeconfig server).
	PublicURL string
	// Config is the "kubernetes" section.
	Config k8sconfig.Config
	// FreshMFAWindow is auth.fresh_mfa_window.
	FreshMFAWindow time.Duration
	// OnDeleted, if set, is called after a cluster was deleted and its
	// agent disconnected, to release per cluster state (informers).
	OnDeleted func(clusterID uuid.UUID)
	// OnRBACChanged, if set, is called after SetRoleBinding or
	// DeleteRoleBinding succeeds (both grant and revoke), to invalidate cached
	// access decisions for the cluster.
	OnRBACChanged func(clusterID uuid.UUID)
}

// Service implements apiv1connect.KubernetesServiceHandler.
type Service struct {
	d      Deps
	tokens *kubeproxy.Tokens
	caData []byte
	log    *slog.Logger
	now    func() time.Time
}

var _ apiv1connect.KubernetesServiceHandler = (*Service)(nil)

// New returns the handlers. Config.KubeconfigCAFile, if set, is read here.
func New(d Deps) (*Service, error) {
	if d.Pool == nil || d.Audit == nil || d.Importer == nil || d.Clusters == nil || d.RBAC == nil || d.Agents == nil {
		return nil, errors.New("k8sapi: all dependencies are required")
	}
	if !strings.HasPrefix(d.PublicURL, "https://") {
		return nil, errors.New("k8sapi: public_url must be https")
	}
	if d.FreshMFAWindow <= 0 {
		return nil, errors.New("k8sapi: fresh MFA window must be positive")
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	s := &Service{d: d, tokens: kubeproxy.NewTokens(d.Config), log: d.Log, now: time.Now}
	if f := d.Config.KubeconfigCAFile; f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("kubernetes.kubeconfig_ca_file: %w", err)
		}
		if blk, _ := pem.Decode(b); blk == nil || blk.Type != "CERTIFICATE" || len(b) > 64<<10 {
			return nil, errors.New("kubernetes.kubeconfig_ca_file: no PEM certificate (or larger than 64 KiB)")
		}
		s.caData = b
	}
	return s, nil
}

// --- helpers -----------------------------------------------------------------

func principal(ctx context.Context) auth.Principal {
	p, _ := auth.PrincipalFrom(ctx)
	return p
}

func actorEntry(ctx context.Context, action, kind, id string) audit.Entry {
	p := principal(ctx)
	return audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil},
		Actor:       p.Username, IP: web.ClientIP(ctx), Action: action, TargetKind: kind, TargetID: id,
		Details: map[string]any{}, Result: audit.ResultOK,
	}
}

func rbacActor(ctx context.Context) rbac.Actor {
	p := principal(ctx)
	return rbac.Actor{UserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil}, Username: p.Username, IP: web.ClientIP(ctx)}
}

// fail audits a failed request (denied for client errors, error otherwise)
// and returns err.
func (s *Service) fail(ctx context.Context, e audit.Entry, err error) error {
	msg := "internal error"
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		msg = cerr.Message()
		switch cerr.Code() {
		case connect.CodeInvalidArgument, connect.CodeNotFound, connect.CodeAlreadyExists,
			connect.CodeFailedPrecondition, connect.CodePermissionDenied, connect.CodeResourceExhausted:
			e.Result = audit.ResultDenied
		default:
			e.Result = audit.ResultError
		}
	} else {
		e.Result = audit.ResultError
	}
	e.Error = msg
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if aerr := s.d.Audit.Write(actx, e); aerr != nil {
		s.log.Error("audit failed request", "action", e.Action, "err", aerr)
	}
	return err
}

func (s *Service) internal(what string, err error) error {
	s.log.Error(what, "err", err)
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

func invalidf(format string, args ...any) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, args...))
}

func notFound(what string) error {
	return connect.NewError(connect.CodeNotFound, fmt.Errorf("%s not found", what))
}

func parseID(s, what string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id == uuid.Nil || len(s) != 36 {
		return uuid.Nil, invalidf("invalid %s", what)
	}
	return id, nil
}

func isUniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

func ts(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func tsp(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return ts(*t)
}

// inTx runs fn in a transaction.
func (s *Service) inTx(ctx context.Context, fn func(pgx.Tx, *sqlc.Queries) error) error {
	tx, err := s.d.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := fn(tx, sqlc.New(s.d.Pool).WithTx(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func modeToProto(m string) apiv1.K8SAgentMode {
	switch m {
	case importer.ModeFull:
		return apiv1.K8SAgentMode_K8S_AGENT_MODE_FULL
	case importer.ModeReadonly:
		return apiv1.K8SAgentMode_K8S_AGENT_MODE_READONLY
	}
	return apiv1.K8SAgentMode_K8S_AGENT_MODE_UNSPECIFIED
}

func modeFromProto(m apiv1.K8SAgentMode) (string, error) {
	switch m {
	case apiv1.K8SAgentMode_K8S_AGENT_MODE_FULL:
		return importer.ModeFull, nil
	case apiv1.K8SAgentMode_K8S_AGENT_MODE_READONLY:
		return importer.ModeReadonly, nil
	}
	return "", invalidf("mode must be full or readonly")
}

func statusToProto(s string) apiv1.K8SClusterStatus {
	switch s {
	case clusters.StatusPending:
		return apiv1.K8SClusterStatus_K8S_CLUSTER_STATUS_PENDING
	case clusters.StatusOnline:
		return apiv1.K8SClusterStatus_K8S_CLUSTER_STATUS_ONLINE
	case clusters.StatusDegraded:
		return apiv1.K8SClusterStatus_K8S_CLUSTER_STATUS_DEGRADED
	case clusters.StatusOffline:
		return apiv1.K8SClusterStatus_K8S_CLUSTER_STATUS_OFFLINE
	}
	return apiv1.K8SClusterStatus_K8S_CLUSTER_STATUS_UNSPECIFIED
}

func (s *Service) clusterProto(c sqlc.K8sCluster) *apiv1.K8SCluster {
	out := &apiv1.K8SCluster{
		Id: c.ID.String(), Name: c.Name, Origin: c.Origin, Distribution: c.Distribution, Version: c.Version,
		Mode: modeToProto(c.AgentMode), Status: statusToProto(c.Status), NodeCount: uint32(max(c.NodeCount, 0)),
		LastSeenAt: tsp(c.LastSeenAt), CreatedAt: ts(c.CreatedAt),
	}
	var h clusters.APIHealth
	if len(c.ApiHealth) > 0 && json.Unmarshal(c.ApiHealth, &h) == nil {
		out.ReadyNodeCount, out.ApiServerReachable, out.HealthError = h.ReadyNodeCount, h.APIServerReachable, h.Error
	}
	if a, ok := s.d.Agents.Agent(c.ID); ok {
		out.AgentConnected, out.AgentVersion = true, a.Version
	}
	return out
}

func tokenProto(r sqlc.ListKubeconfigTokensRow) *apiv1.KubeconfigToken {
	return &apiv1.KubeconfigToken{
		Id: r.ID.String(), UserId: r.UserID.String(), Username: r.Username, ClusterId: r.K8sClusterID.String(),
		ClusterName: r.ClusterName, Name: r.Name, CreatedAt: ts(r.CreatedAt), ExpiresAt: ts(r.ExpiresAt),
		RevokedAt: tsp(r.RevokedAt), LastUsedAt: tsp(r.LastUsedAt),
	}
}

// --- clusters ------------------------------------------------------------------

// ListClusters implements KubernetesServiceHandler.
func (s *Service) ListClusters(ctx context.Context, _ *connect.Request[apiv1.ListK8SClustersRequest]) (*connect.Response[apiv1.ListK8SClustersResponse], error) {
	rows, err := s.d.Clusters.List(ctx)
	if err != nil {
		return nil, s.internal("list k8s clusters", err)
	}
	out := &apiv1.ListK8SClustersResponse{}
	for _, c := range rows {
		out.Clusters = append(out.Clusters, s.clusterProto(c))
	}
	return connect.NewResponse(out), nil
}

// GetCluster implements KubernetesServiceHandler.
func (s *Service) GetCluster(ctx context.Context, req *connect.Request[apiv1.GetK8SClusterRequest]) (*connect.Response[apiv1.GetK8SClusterResponse], error) {
	id, err := parseID(req.Msg.GetId(), "cluster id")
	if err != nil {
		return nil, err
	}
	d, err := s.d.Clusters.Get(ctx, id, s.d.Agents.IsConnected(id))
	if errors.Is(err, clusters.ErrNotFound) {
		return nil, notFound("cluster")
	} else if err != nil {
		return nil, s.internal("get k8s cluster", err)
	}
	out := &apiv1.GetK8SClusterResponse{Cluster: s.clusterProto(d.Cluster), UnlinkedNodes: d.UnlinkedNodes, SuggestionsError: d.SuggestionError}
	for _, m := range d.Memberships {
		out.Memberships = append(out.Memberships, &apiv1.K8SMembership{ServerId: m.ServerID.String(), ServerName: m.ServerName,
			NodeName: m.NodeName, Role: m.Role, JoinedAt: ts(m.JoinedAt)})
	}
	for _, sg := range d.Suggestions {
		out.Suggestions = append(out.Suggestions, &apiv1.K8SNodeLinkSuggestion{NodeName: sg.NodeName, ServerId: sg.ServerID.String(),
			ServerName: sg.ServerName, MatchedBy: sg.Match, Role: sg.Role})
	}
	return connect.NewResponse(out), nil
}

// CreateImport implements KubernetesServiceHandler.
func (s *Service) CreateImport(ctx context.Context, req *connect.Request[apiv1.CreateK8SImportRequest]) (*connect.Response[apiv1.CreateK8SImportResponse], error) {
	name := strings.TrimSpace(req.Msg.GetName())
	entry := actorEntry(ctx, ActionImport, targetCluster, "")
	entry.Details["name"] = name
	mode, err := modeFromProto(req.Msg.GetMode())
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	entry.Details["mode"] = mode
	p := principal(ctx)
	if !p.FreshMFA(s.now(), s.d.FreshMFAWindow) {
		return nil, s.fail(ctx, entry, auth.FreshMFAError())
	}
	var imp importer.Import
	err = s.inTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		var err error
		imp, err = s.d.Importer.CreateImport(ctx, q, importer.Request{Name: name, Mode: mode, CreatedBy: p.UserID})
		if err != nil {
			return err
		}
		e := entry
		e.TargetID = imp.Cluster.ID.String()
		e.Details["token_id"] = imp.TokenID.String()
		e.Details["expires_at"] = imp.ExpiresAt.UTC().Format(time.RFC3339)
		return s.d.Audit.WriteTx(ctx, tx, e)
	})
	if err != nil {
		switch {
		case errors.Is(err, importer.ErrInvalidName), errors.Is(err, importer.ErrInvalidMode):
			err = connect.NewError(connect.CodeInvalidArgument, err)
		case errors.Is(err, importer.ErrNameTaken), isUniqueViolation(err):
			err = connect.NewError(connect.CodeAlreadyExists, importer.ErrNameTaken)
		case errors.Is(err, importer.ErrNoImage):
			err = connect.NewError(connect.CodeFailedPrecondition, err)
		default:
			err = s.internal("create import", err)
		}
		return nil, s.fail(ctx, entry, err)
	}
	return connect.NewResponse(&apiv1.CreateK8SImportResponse{
		Cluster: s.clusterProto(imp.Cluster), Token: imp.Token, ExpiresAt: ts(imp.ExpiresAt),
		ManifestUrl: imp.ManifestURL, KubectlCommand: imp.KubectlCommand,
	}), nil
}

// DeleteCluster implements KubernetesServiceHandler.
func (s *Service) DeleteCluster(ctx context.Context, req *connect.Request[apiv1.DeleteK8SClusterRequest]) (*connect.Response[apiv1.DeleteK8SClusterResponse], error) {
	entry := actorEntry(ctx, ActionDelete, targetCluster, req.Msg.GetId())
	id, err := parseID(req.Msg.GetId(), "cluster id")
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	cl, err := sqlc.New(s.d.Pool).GetK8sCluster(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.fail(ctx, entry, notFound("cluster"))
	} else if err != nil {
		return nil, s.fail(ctx, entry, s.internal("get k8s cluster", err))
	}
	entry.Details["name"] = cl.Name
	if req.Msg.GetConfirmName() != cl.Name {
		return nil, s.fail(ctx, entry, invalidf("confirm_name does not match the cluster name"))
	}
	if !principal(ctx).FreshMFA(s.now(), s.d.FreshMFAWindow) {
		return nil, s.fail(ctx, entry, auth.FreshMFAError())
	}
	err = s.inTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		_, revoked, err := clusters.Delete(ctx, q, id)
		if err != nil {
			return err
		}
		e := entry
		e.Details["origin"] = cl.Origin
		e.Details["revoked_certificates"] = revoked
		return s.d.Audit.WriteTx(ctx, tx, e)
	})
	if errors.Is(err, clusters.ErrNotFound) {
		return nil, s.fail(ctx, entry, notFound("cluster"))
	} else if err != nil {
		return nil, s.fail(ctx, entry, s.internal("delete k8s cluster", err))
	}
	s.d.Agents.Disconnect(id)
	if s.d.OnDeleted != nil {
		s.d.OnDeleted(id)
	}
	return connect.NewResponse(&apiv1.DeleteK8SClusterResponse{CleanupCommand: clusters.CleanupCommand()}), nil
}

// --- kubeconfig tokens -----------------------------------------------------------

// CreateKubeconfig implements KubernetesServiceHandler.
func (s *Service) CreateKubeconfig(ctx context.Context, req *connect.Request[apiv1.CreateKubeconfigRequest]) (*connect.Response[apiv1.CreateKubeconfigResponse], error) {
	p := principal(ctx)
	entry := actorEntry(ctx, ActionKubeconfig, targetKubeconfigToken, "")
	entry.Details["cluster_id"] = req.Msg.GetClusterId()
	clusterID, err := parseID(req.Msg.GetClusterId(), "cluster id")
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	if err := tunnel.ValidateUsername(p.Username); err != nil {
		return nil, s.fail(ctx, entry, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("your username cannot be used as a Kubernetes identity: %w", err)))
	}
	ttl := time.Duration(req.Msg.GetTtlSeconds()) * time.Second
	if _, err := s.tokens.TTL(ttl); err != nil {
		return nil, s.fail(ctx, entry, connect.NewError(connect.CodeInvalidArgument, err))
	}
	if !p.FreshMFA(s.now(), s.d.FreshMFAWindow) {
		return nil, s.fail(ctx, entry, auth.FreshMFAError())
	}
	var created kubeproxy.Created
	err = s.inTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		var err error
		created, err = s.tokens.Create(ctx, q, kubeproxy.CreateParams{UserID: p.UserID, ClusterID: clusterID, Name: req.Msg.GetName(), TTL: ttl})
		if err != nil {
			return err
		}
		e := entry
		e.TargetID = created.Row.ID.String()
		e.Details["cluster"] = created.Cluster.Name
		e.Details["expires_at"] = created.Row.ExpiresAt.UTC().Format(time.RFC3339)
		e.Details["name"] = created.Row.Name
		return s.d.Audit.WriteTx(ctx, tx, e)
	})
	if err != nil {
		switch {
		case errors.Is(err, kubeproxy.ErrUnknownCluster):
			err = notFound("cluster")
		case errors.Is(err, kubeproxy.ErrInvalidName), errors.Is(err, kubeproxy.ErrInvalidTTL):
			err = connect.NewError(connect.CodeInvalidArgument, err)
		case errors.Is(err, kubeproxy.ErrTooManyTokens):
			err = connect.NewError(connect.CodeResourceExhausted, err)
		case errors.Is(err, kubeproxy.ErrUserDisabled), errors.Is(err, kubeproxy.ErrUnknownUser):
			err = connect.NewError(connect.CodePermissionDenied, err)
		default:
			err = s.internal("create kubeconfig token", err)
		}
		return nil, s.fail(ctx, entry, err)
	}
	kc, err := kubeproxy.Kubeconfig(kubeproxy.KubeconfigParams{PublicURL: s.d.PublicURL, ClusterID: clusterID,
		ClusterName: created.Cluster.Name, Username: p.Username, Token: created.Token, CAData: s.caData})
	if err != nil {
		return nil, s.internal("render kubeconfig", err)
	}
	r := created.Row
	return connect.NewResponse(&apiv1.CreateKubeconfigResponse{Kubeconfig: string(kc), Token: tokenProto(sqlc.ListKubeconfigTokensRow{
		ID: r.ID, UserID: r.UserID, K8sClusterID: r.K8sClusterID, Name: r.Name, ExpiresAt: r.ExpiresAt, CreatedAt: r.CreatedAt,
		Username: p.Username, ClusterName: created.Cluster.Name,
	})}), nil
}

// ListKubeconfigTokens implements KubernetesServiceHandler.
func (s *Service) ListKubeconfigTokens(ctx context.Context, req *connect.Request[apiv1.ListKubeconfigTokensRequest]) (*connect.Response[apiv1.ListKubeconfigTokensResponse], error) {
	p := principal(ctx)
	params := sqlc.ListKubeconfigTokensParams{IncludeEnded: req.Msg.GetIncludeEnded()}
	if req.Msg.GetAllUsers() {
		if p.Role < auth.RoleAdmin {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("listing the tokens of all users requires the admin role"))
		}
	} else {
		params.UserID = uuid.NullUUID{UUID: p.UserID, Valid: true}
	}
	if c := req.Msg.GetClusterId(); c != "" {
		id, err := parseID(c, "cluster id")
		if err != nil {
			return nil, err
		}
		params.ClusterID = uuid.NullUUID{UUID: id, Valid: true}
	}
	rows, err := sqlc.New(s.d.Pool).ListKubeconfigTokens(ctx, params)
	if err != nil {
		return nil, s.internal("list kubeconfig tokens", err)
	}
	out := &apiv1.ListKubeconfigTokensResponse{}
	for _, r := range rows {
		out.Tokens = append(out.Tokens, tokenProto(r))
	}
	return connect.NewResponse(out), nil
}

// RevokeKubeconfigToken implements KubernetesServiceHandler.
func (s *Service) RevokeKubeconfigToken(ctx context.Context, req *connect.Request[apiv1.RevokeKubeconfigTokenRequest]) (*connect.Response[apiv1.RevokeKubeconfigTokenResponse], error) {
	p := principal(ctx)
	entry := actorEntry(ctx, ActionRevokeToken, targetKubeconfigToken, req.Msg.GetId())
	id, err := parseID(req.Msg.GetId(), "token id")
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	tok, err := sqlc.New(s.d.Pool).GetKubeconfigToken(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && tok.UserID != p.UserID && p.Role < auth.RoleAdmin) {
		// Other users' tokens are invisible to non-admins.
		return nil, s.fail(ctx, entry, notFound("token"))
	} else if err != nil {
		return nil, s.fail(ctx, entry, s.internal("get kubeconfig token", err))
	}
	entry.Details["user_id"] = tok.UserID.String()
	entry.Details["cluster_id"] = tok.K8sClusterID.String()
	err = s.inTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		if _, err := q.RevokeKubeconfigToken(ctx, id); err != nil {
			return err
		}
		return s.d.Audit.WriteTx(ctx, tx, entry)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.fail(ctx, entry, connect.NewError(connect.CodeFailedPrecondition, errors.New("token already revoked")))
	} else if err != nil {
		return nil, s.fail(ctx, entry, s.internal("revoke kubeconfig token", err))
	}
	return connect.NewResponse(&apiv1.RevokeKubeconfigTokenResponse{}), nil
}

// --- RBAC ------------------------------------------------------------------------

func bindingProto(clusterID uuid.UUID, b rbac.Binding, createdBy string, createdAt time.Time) *apiv1.K8SRoleBinding {
	out := &apiv1.K8SRoleBinding{ClusterId: clusterID.String(), Namespace: b.Namespace, SubjectKind: b.SubjectKind, Subject: b.Subject,
		ClusterRole: b.ClusterRole, KubernetesSubject: b.KubernetesSubject().Name, IsDefault: b.Default, CreatedBy: createdBy, CreatedAt: ts(createdAt)}
	if b.ID != uuid.Nil {
		out.Id = b.ID.String()
	}
	return out
}

func driftProto(ch []rbac.Change) []*apiv1.K8SRBACDrift {
	out := make([]*apiv1.K8SRBACDrift, 0, len(ch))
	for _, c := range ch {
		out = append(out, &apiv1.K8SRBACDrift{Kind: c.Op, ObjectKind: c.Kind, Namespace: c.Namespace, Name: c.Name, Detail: c.Reason})
	}
	return out
}

// ListRoleBindings implements KubernetesServiceHandler.
func (s *Service) ListRoleBindings(ctx context.Context, req *connect.Request[apiv1.ListK8SRoleBindingsRequest]) (*connect.Response[apiv1.ListK8SRoleBindingsResponse], error) {
	id, err := parseID(req.Msg.GetClusterId(), "cluster id")
	if err != nil {
		return nil, err
	}
	q := sqlc.New(s.d.Pool)
	cl, err := q.GetK8sCluster(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound("cluster")
	} else if err != nil {
		return nil, s.internal("get k8s cluster", err)
	}
	rows, err := q.ListK8sRoleBindings(ctx, id)
	if err != nil {
		return nil, s.internal("list role bindings", err)
	}
	meta := map[uuid.UUID]sqlc.K8sRoleBinding{}
	ov := make([]rbac.Binding, 0, len(rows))
	for _, r := range rows {
		meta[r.ID] = r
		ov = append(ov, rbac.FromRow(r))
	}
	out := &apiv1.ListK8SRoleBindingsResponse{Managed: cl.AgentMode == importer.ModeFull}
	for _, b := range rbac.Effective(ov) {
		m := meta[b.ID]
		out.Bindings = append(out.Bindings, bindingProto(id, b, m.CreatedBy, m.CreatedAt))
	}
	if out.Managed {
		if !s.d.Agents.IsConnected(id) {
			out.DriftError = "cluster agent not connected"
		} else if ch, err := s.d.RBAC.Drift(ctx, id); err != nil {
			out.DriftError = err.Error()
		} else {
			out.Drift = driftProto(ch)
		}
	}
	return connect.NewResponse(out), nil
}

// reconcileAfterChange applies the bindings right away when possible; a
// failure is reported (the periodic job retries).
func (s *Service) reconcileAfterChange(ctx context.Context, id uuid.UUID) string {
	if !s.d.Agents.IsConnected(id) {
		return "cluster agent not connected; the bindings are applied when it reconnects (job " + rbac.JobKind + ")"
	}
	if _, err := s.d.RBAC.Reconcile(ctx, id, rbacActor(ctx)); err != nil {
		return err.Error()
	}
	return ""
}

// SetRoleBinding implements KubernetesServiceHandler.
func (s *Service) SetRoleBinding(ctx context.Context, req *connect.Request[apiv1.SetK8SRoleBindingRequest]) (*connect.Response[apiv1.SetK8SRoleBindingResponse], error) {
	m := req.Msg
	entry := actorEntry(ctx, ActionBindingSet, targetRoleBinding, "")
	entry.Details["cluster_id"] = m.GetClusterId()
	entry.Details["namespace"] = m.GetNamespace()
	entry.Details["subject_kind"] = m.GetSubjectKind()
	entry.Details["subject"] = m.GetSubject()
	entry.Details["cluster_role"] = m.GetClusterRole()
	id, err := parseID(m.GetClusterId(), "cluster id")
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	b := rbac.Binding{Namespace: strings.TrimSpace(m.GetNamespace()), SubjectKind: m.GetSubjectKind(),
		Subject: strings.TrimSpace(m.GetSubject()), ClusterRole: strings.TrimSpace(m.GetClusterRole())}
	if err := b.Validate(); err != nil {
		return nil, s.fail(ctx, entry, connect.NewError(connect.CodeInvalidArgument, err))
	}
	p := principal(ctx)
	if p.Role < auth.RoleAdmin {
		return nil, s.fail(ctx, entry, connect.NewError(connect.CodePermissionDenied, errors.New("setting role bindings requires the admin role")))
	}
	if tok, isTok := auth.APITokenFrom(ctx); isTok && !tok.Dangerous {
		return nil, s.fail(ctx, entry, auth.FreshMFAError())
	}
	if !p.FreshMFA(s.now(), s.d.FreshMFAWindow) {
		return nil, s.fail(ctx, entry, auth.FreshMFAError())
	}
	var row sqlc.K8sRoleBinding
	err = s.inTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		cl, err := q.GetK8sCluster(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound("cluster")
		} else if err != nil {
			return err
		}
		if cl.AgentMode != importer.ModeFull {
			return connect.NewError(connect.CodeFailedPrecondition, rbac.ErrReadonlyCluster)
		}
		if b.SubjectKind == rbac.SubjectUser {
			u, err := q.GetUserByUsernameForK8s(ctx, b.Subject)
			if errors.Is(err, pgx.ErrNoRows) {
				return notFound("user")
			} else if err != nil {
				return err
			}
			b.Subject = u.Username
		}
		bid, err := uuid.NewV7()
		if err != nil {
			return err
		}
		ns := pgtype.Text{String: b.Namespace, Valid: b.Namespace != ""}
		row, err = q.CreateK8sRoleBinding(ctx, sqlc.CreateK8sRoleBindingParams{ID: bid, K8sClusterID: id, Namespace: ns,
			SubjectKind: b.SubjectKind, Subject: b.Subject, K8sClusterRole: b.ClusterRole, CreatedBy: p.Username})
		if err != nil {
			if isUniqueViolation(err) {
				return connect.NewError(connect.CodeAlreadyExists, errors.New("this binding exists"))
			}
			return err
		}
		e := entry
		e.TargetID = row.ID.String()
		e.Details["kubernetes_subject"] = b.KubernetesSubject().Name
		return s.d.Audit.WriteTx(ctx, tx, e)
	})
	if err != nil {
		var cerr *connect.Error
		if !errors.As(err, &cerr) {
			err = s.internal("set role binding", err)
		}
		return nil, s.fail(ctx, entry, err)
	}
	b = rbac.FromRow(row)
	reconcileErr := s.reconcileAfterChange(ctx, id)
	if s.d.OnRBACChanged != nil {
		s.d.OnRBACChanged(id)
	}
	return connect.NewResponse(&apiv1.SetK8SRoleBindingResponse{Binding: bindingProto(id, b, row.CreatedBy, row.CreatedAt),
		ReconcileError: reconcileErr}), nil
}

// DeleteRoleBinding implements KubernetesServiceHandler.
func (s *Service) DeleteRoleBinding(ctx context.Context, req *connect.Request[apiv1.DeleteK8SRoleBindingRequest]) (*connect.Response[apiv1.DeleteK8SRoleBindingResponse], error) {
	entry := actorEntry(ctx, ActionBindingDelete, targetRoleBinding, req.Msg.GetId())
	id, err := parseID(req.Msg.GetId(), "binding id")
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	p := principal(ctx)
	if p.Role < auth.RoleAdmin {
		return nil, s.fail(ctx, entry, connect.NewError(connect.CodePermissionDenied, errors.New("deleting role bindings requires the admin role")))
	}
	if tok, isTok := auth.APITokenFrom(ctx); isTok && !tok.Dangerous {
		return nil, s.fail(ctx, entry, auth.FreshMFAError())
	}
	if !p.FreshMFA(s.now(), s.d.FreshMFAWindow) {
		return nil, s.fail(ctx, entry, auth.FreshMFAError())
	}
	var row sqlc.K8sRoleBinding
	err = s.inTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		var err error
		row, err = q.DeleteK8sRoleBinding(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound("binding")
		} else if err != nil {
			return err
		}
		e := entry
		e.Details["cluster_id"] = row.K8sClusterID.String()
		e.Details["subject_kind"] = row.SubjectKind
		e.Details["subject"] = row.Subject
		e.Details["cluster_role"] = row.K8sClusterRole
		if row.Namespace.Valid {
			e.Details["namespace"] = row.Namespace.String
		}
		return s.d.Audit.WriteTx(ctx, tx, e)
	})
	if err != nil {
		var cerr *connect.Error
		if !errors.As(err, &cerr) {
			err = s.internal("delete role binding", err)
		}
		return nil, s.fail(ctx, entry, err)
	}
	reconcileErr := s.reconcileAfterChange(ctx, row.K8sClusterID)
	if s.d.OnRBACChanged != nil {
		s.d.OnRBACChanged(row.K8sClusterID)
	}
	return connect.NewResponse(&apiv1.DeleteK8SRoleBindingResponse{ReconcileError: reconcileErr}), nil
}

// --- node links --------------------------------------------------------------------

// ConfirmNodeLink implements KubernetesServiceHandler.
func (s *Service) ConfirmNodeLink(ctx context.Context, req *connect.Request[apiv1.ConfirmK8SNodeLinkRequest]) (*connect.Response[apiv1.ConfirmK8SNodeLinkResponse], error) {
	m := req.Msg
	entry := actorEntry(ctx, ActionNodeLink, targetServer, m.GetServerId())
	entry.Details["cluster_id"] = m.GetClusterId()
	entry.Details["node_name"] = m.GetNodeName()
	entry.Details["role"] = m.GetRole()
	clusterID, err := parseID(m.GetClusterId(), "cluster id")
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	serverID, err := parseID(m.GetServerId(), "server id")
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	if !s.d.Agents.IsConnected(clusterID) {
		return nil, s.fail(ctx, entry, connect.NewError(connect.CodeFailedPrecondition, errors.New("cluster agent not connected")))
	}
	var ms sqlc.K8sMembership
	err = s.inTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		var err error
		ms, err = s.d.Clusters.ConfirmLink(ctx, q, clusters.LinkRequest{ClusterID: clusterID, ServerID: serverID,
			NodeName: m.GetNodeName(), Role: m.GetRole(), ConfirmedBy: principal(ctx).Username})
		if err != nil {
			return err
		}
		e := entry
		e.Details["role"] = ms.Role
		return s.d.Audit.WriteTx(ctx, tx, e)
	})
	if err != nil {
		switch {
		case errors.Is(err, clusters.ErrInvalidNode), errors.Is(err, clusters.ErrInvalidRole):
			err = connect.NewError(connect.CodeInvalidArgument, err)
		case errors.Is(err, clusters.ErrNotFound):
			err = notFound("cluster")
		case errors.Is(err, clusters.ErrNodeNotFound):
			err = connect.NewError(connect.CodeNotFound, err)
		case errors.Is(err, clusters.ErrAlreadyLinked):
			err = connect.NewError(connect.CodeAlreadyExists, err)
		default:
			var pg *pgconn.PgError
			if errors.As(err, &pg) && pg.Code == "23503" {
				err = notFound("server")
			} else {
				err = s.internal("confirm node link", err)
			}
		}
		return nil, s.fail(ctx, entry, err)
	}
	return connect.NewResponse(&apiv1.ConfirmK8SNodeLinkResponse{Membership: &apiv1.K8SMembership{ServerId: ms.ServerID.String(),
		NodeName: ms.NodeName, Role: ms.Role, JoinedAt: ts(ms.JoinedAt)}}), nil
}

// UnlinkNode implements KubernetesServiceHandler.
func (s *Service) UnlinkNode(ctx context.Context, req *connect.Request[apiv1.UnlinkK8SNodeRequest]) (*connect.Response[apiv1.UnlinkK8SNodeResponse], error) {
	entry := actorEntry(ctx, ActionNodeUnlink, targetServer, req.Msg.GetServerId())
	entry.Details["cluster_id"] = req.Msg.GetClusterId()
	clusterID, err := parseID(req.Msg.GetClusterId(), "cluster id")
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	serverID, err := parseID(req.Msg.GetServerId(), "server id")
	if err != nil {
		return nil, s.fail(ctx, entry, err)
	}
	err = s.inTx(ctx, func(tx pgx.Tx, q *sqlc.Queries) error {
		ms, err := s.d.Clusters.Unlink(ctx, q, clusterID, serverID)
		if err != nil {
			return err
		}
		e := entry
		e.Details["node_name"] = ms.NodeName
		return s.d.Audit.WriteTx(ctx, tx, e)
	})
	if errors.Is(err, clusters.ErrNotLinked) {
		return nil, s.fail(ctx, entry, connect.NewError(connect.CodeNotFound, err))
	} else if err != nil {
		return nil, s.fail(ctx, entry, s.internal("unlink node", err))
	}
	return connect.NewResponse(&apiv1.UnlinkK8SNodeResponse{}), nil
}
