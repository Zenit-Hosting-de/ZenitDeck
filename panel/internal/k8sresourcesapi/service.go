// Package k8sresourcesapi implements the Connect handlers of
// K8sResourceService (proto/zenitdeck/api/v1/k8sresources.proto): the
// Kubernetes resource explorer (docs/ARCHITECTURE.md 5.2) and exec into pods
// over the web terminal infrastructure (exec.go).
//
// Identity: every request runs impersonated as the acting user
// (informers.UserClients, tunnel.Factory.UserConfig), so Kubernetes RBAC
// decides on top of the panel roles. WatchResources and ListEvents serve
// from the shared informer cache (background identity) after a
// SelfSubjectAccessReview of the user (informers.AccessChecker).
//
// Access (Policy, SECURITY.md 4.5/4.6):
//   - ListAPIResources, ListResources, GetResource, WatchResources,
//     GetPodLogs, ListEvents: readonly (Secrets: operator; values masked;
//     never watched)
//   - ApplyResource, DeleteResource, ScaleResource, RestartWorkload:
//     operator; deleting a cluster-scoped object needs confirm_name,
//     deleting a namespace also a fresh second factor
//   - RevealSecret: operator + fresh second factor (configurable)
//   - CreateExecTicket: exec.min_role (default operator) + fresh second
//     factor (configurable)
//
// Every state-changing call (and RevealSecret, CreateExecTicket) is
// audited with cluster, resource, namespace, name, verb, dry_run and result.
package k8sresourcesapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/informers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/terminal"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// Policy returns the access policy of K8sResourceService (merge into
// api.Policy()).
func Policy() map[string]auth.Access {
	ro, op := auth.Access{MinRole: auth.RoleReadonly}, auth.Access{MinRole: auth.RoleOperator}
	return map[string]auth.Access{
		apiv1connect.K8SResourceServiceListAPIResourcesProcedure: ro,
		apiv1connect.K8SResourceServiceListResourcesProcedure:    ro,
		apiv1connect.K8SResourceServiceGetResourceProcedure:      ro,
		apiv1connect.K8SResourceServiceWatchResourcesProcedure:   ro,
		apiv1connect.K8SResourceServiceGetPodLogsProcedure:       ro,
		apiv1connect.K8SResourceServiceListEventsProcedure:       ro,
		apiv1connect.K8SResourceServiceApplyResourceProcedure:    op,
		apiv1connect.K8SResourceServiceDeleteResourceProcedure:   op,
		apiv1connect.K8SResourceServiceScaleResourceProcedure:    op,
		apiv1connect.K8SResourceServiceRestartWorkloadProcedure:  op,
		apiv1connect.K8SResourceServiceRevealSecretProcedure:     op,
		apiv1connect.K8SResourceServiceCreateExecTicketProcedure: op,
	}
}

// Audit actions and target kind.
const (
	ActionApply     = "k8s.resource.apply"
	ActionDelete    = "k8s.resource.delete"
	ActionScale     = "k8s.resource.scale"
	ActionRestart   = "k8s.workload.restart"
	ActionReveal    = "k8s.secret.reveal"
	ActionExec      = "k8s.pod.exec"
	targetResource  = "k8s_resource"
	minSecretReader = auth.RoleOperator
)

// ErrClusterNotFound is returned by ClusterLookup for unknown clusters.
var ErrClusterNotFound = errors.New("cluster not found")

// ClusterInfo is what the handlers need to know about a cluster.
type ClusterInfo struct {
	Name string
	// ReadOnly is true for clusters imported in agent mode readonly (the
	// cluster agent refuses every write).
	ReadOnly bool
}

// ClusterLookup returns cluster records.
type ClusterLookup interface {
	Cluster(ctx context.Context, id uuid.UUID) (ClusterInfo, error)
}

// PGClusters implements ClusterLookup with the k8s_clusters table.
type PGClusters struct{ Pool *pgxpool.Pool }

// Cluster implements ClusterLookup.
func (p PGClusters) Cluster(ctx context.Context, id uuid.UUID) (ClusterInfo, error) {
	c, err := sqlc.New(p.Pool).GetK8sCluster(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ClusterInfo{}, ErrClusterNotFound
	}
	if err != nil {
		return ClusterInfo{}, err
	}
	return ClusterInfo{Name: c.Name, ReadOnly: c.AgentMode == "readonly"}, nil
}

// Agents reports cluster agent connections (*tunnel.Gateway).
type Agents interface {
	IsConnected(clusterID uuid.UUID) bool
}

// Watcher is the informer cache (*informers.Manager).
type Watcher interface {
	Subscribe(ctx context.Context, clusterID uuid.UUID, gvr schema.GroupVersionResource, f informers.Filter) (*informers.Subscription, error)
	List(ctx context.Context, clusterID uuid.UUID, gvr schema.GroupVersionResource, f informers.Filter) ([]*unstructured.Unstructured, error)
}

// APIDiscovery is the discovery cache (*informers.Discovery).
type APIDiscovery interface {
	Get(ctx context.Context, clusterID uuid.UUID, refresh bool) (*informers.DiscoveryResult, error)
	Resolve(ctx context.Context, clusterID uuid.UUID, gvr schema.GroupVersionResource) (informers.APIResource, error)
	ResolveKind(ctx context.Context, clusterID uuid.UUID, gvk schema.GroupVersionKind) (informers.APIResource, error)
}

// AccessReviewer checks Kubernetes RBAC of a user (*informers.AccessChecker).
type AccessReviewer interface {
	CheckAll(ctx context.Context, r informers.AccessRequest, verbs ...string) error
}

// Auditor writes audit entries (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
}

var (
	_ Watcher        = (*informers.Manager)(nil)
	_ APIDiscovery   = (*informers.Discovery)(nil)
	_ AccessReviewer = (*informers.AccessChecker)(nil)
	_ Agents         = (*tunnel.Gateway)(nil)
	_ Auditor        = (*audit.Logger)(nil)
)

// PrincipalRevalidator optionally re-checks the acting user's current
// ZenitDeck account status and role for long-lived streams (WatchResources,
// GetPodLogs with follow=true).
type PrincipalRevalidator interface {
	RevalidatePrincipal(ctx context.Context, p auth.Principal) (auth.Principal, error)
}

// PGPrincipalRevalidator implements PrincipalRevalidator against the users table.
type PGPrincipalRevalidator struct {
	Pool *pgxpool.Pool
	Now  func() time.Time
}

// RevalidatePrincipal implements PrincipalRevalidator.
func (r PGPrincipalRevalidator) RevalidatePrincipal(ctx context.Context, p auth.Principal) (auth.Principal, error) {
	if r.Pool == nil {
		return auth.Principal{}, errors.New("principal revalidator pool is nil")
	}
	u, err := sqlc.New(r.Pool).GetUser(ctx, p.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return auth.Principal{}, auth.ErrUnauthenticated
	}
	if err != nil {
		return auth.Principal{}, err
	}
	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	if u.Disabled || (u.LockedUntil != nil && u.LockedUntil.After(now)) {
		return auth.Principal{}, auth.ErrUnauthenticated
	}
	role, err := auth.ParseRole(u.Role)
	if err != nil || role == auth.RoleNone {
		return auth.Principal{}, auth.ErrUnauthenticated
	}
	return auth.Principal{
		UserID:   u.ID,
		Username: u.Username,
		Role:     role,
		MFA:      p.MFA,
		MFAAt:    p.MFAAt,
	}, nil
}

// Deps are the collaborators.
type Deps struct {
	Config    Config
	Clients   informers.UserClients
	Watcher   Watcher
	Discovery APIDiscovery
	Access    AccessReviewer
	Clusters  ClusterLookup
	Agents    Agents
	Audit     Auditor
	Log       *slog.Logger
	// FreshMFAWindow is auth.fresh_mfa_window.
	FreshMFAWindow time.Duration
	// PrincipalRevalidator optionally re-checks the ZenitDeck principal's
	// current status and role on long-lived streams (WatchResources and
	// GetPodLogs with follow=true).
	PrincipalRevalidator PrincipalRevalidator
	// ExecTickets is the ticket store of the exec WebSocket handler and
	// ExecTargets the pending exec targets (shared with ExecOpener).
	ExecTickets *terminal.TicketStore
	ExecTargets *ExecTargets
	Now         func() time.Time
	// SessionToken returns the raw session token (default auth.TokenFrom);
	// exec tickets are bound to it.
	SessionToken func(ctx context.Context) string
}

// Service implements apiv1connect.K8SResourceServiceHandler.
type Service struct {
	d           Deps
	cfg         Config
	log         *slog.Logger
	now         func() time.Time
	execMinRole auth.Role
}

var _ apiv1connect.K8SResourceServiceHandler = (*Service)(nil)

// New validates the dependencies and returns the handlers.
func New(d Deps) (*Service, error) {
	if err := d.Config.Validate(); err != nil {
		return nil, err
	}
	if d.Clients == nil || d.Watcher == nil || d.Discovery == nil || d.Access == nil || d.Clusters == nil || d.Agents == nil || d.Audit == nil {
		return nil, errors.New("k8sresourcesapi: incomplete dependencies")
	}
	if d.FreshMFAWindow <= 0 {
		return nil, errors.New("k8sresourcesapi: fresh MFA window must be positive")
	}
	if d.Config.Exec.Enabled && (d.ExecTickets == nil || d.ExecTargets == nil) {
		return nil, errors.New("k8sresourcesapi: exec needs ExecTickets and ExecTargets")
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.SessionToken == nil {
		d.SessionToken = auth.TokenFrom
	}
	role, _ := d.Config.ExecMinRole()
	return &Service{d: d, cfg: d.Config, log: d.Log, now: d.Now, execMinRole: role}, nil
}

// --- helpers -----------------------------------------------------------------

func principal(ctx context.Context) auth.Principal {
	p, _ := auth.PrincipalFrom(ctx)
	return p
}

func kubeUser(p auth.Principal) informers.User {
	return informers.User{Name: p.Username, Roles: []string{p.Role.String()}}
}

// recheckPrincipal verifies the ZenitDeck account is still active and has not
// been downgraded since the stream started (when PrincipalRevalidator is wired).
func (s *Service) recheckPrincipal(ctx context.Context, p auth.Principal) error {
	if s.d.PrincipalRevalidator == nil {
		return nil
	}
	cur, err := s.d.PrincipalRevalidator.RevalidatePrincipal(ctx, p)
	if err != nil {
		if !errors.Is(err, auth.ErrUnauthenticated) {
			s.log.Warn("principal revalidation failed", "user", p.Username, "err", err)
		}
		return auth.ErrUnauthenticated
	}
	if cur.UserID != p.UserID || cur.Username != p.Username || cur.Role < p.Role {
		return connect.NewError(connect.CodePermissionDenied, errors.New("account role or identity changed; reconnect"))
	}
	return nil
}

// target identifies the object of a request.
type target struct {
	cluster   uuid.UUID
	gvr       schema.GroupVersionResource
	namespace string
	name      string
}

func (t target) id() string {
	g := t.gvr.Group
	if g == "" {
		g = "core"
	}
	parts := []string{t.cluster.String(), g, t.gvr.Version, t.gvr.Resource}
	if t.namespace != "" {
		parts = append(parts, t.namespace)
	}
	if t.name != "" {
		parts = append(parts, t.name)
	}
	return strings.Join(parts, "/")
}

// entry builds the audit entry of a write.
func (s *Service) entry(ctx context.Context, action, verb string, t target, dryRun bool) audit.Entry {
	p := principal(ctx)
	return audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil},
		Actor:       p.Username, IP: web.ClientIP(ctx), Action: action, TargetKind: targetResource, TargetID: t.id(),
		Details: map[string]any{
			"cluster_id": t.cluster.String(), "group": t.gvr.Group, "version": t.gvr.Version, "resource": t.gvr.Resource,
			"namespace": t.namespace, "name": t.name, "verb": verb, "dry_run": dryRun,
		},
		Result: audit.ResultOK,
	}
}

func (s *Service) writeAudit(ctx context.Context, e audit.Entry) error {
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := s.d.Audit.Write(actx, e)
	if err != nil {
		s.log.Error("audit write failed", "action", e.Action, "err", err)
	}
	return err
}

// fail audits a failed write (denied for client errors, error otherwise)
// and returns the Connect error.
func (s *Service) fail(ctx context.Context, e audit.Entry, err error) error {
	cerr := s.connectErr(err)
	switch cerr.Code() {
	case connect.CodeInvalidArgument, connect.CodeNotFound, connect.CodeAlreadyExists, connect.CodeAborted,
		connect.CodeFailedPrecondition, connect.CodePermissionDenied, connect.CodeResourceExhausted:
		e.Result = audit.ResultDenied
	default:
		e.Result = audit.ResultError
	}
	e.Error = cerr.Message()
	_ = s.writeAudit(ctx, e)
	return cerr
}

// ok audits a successful write; a failed audit write is reported as
// internal error (the change itself happened and is logged).
func (s *Service) ok(ctx context.Context, e audit.Entry) {
	e.Result = audit.ResultOK
	_ = s.writeAudit(ctx, e)
}

func invalid(err error) *connect.Error { return connect.NewError(connect.CodeInvalidArgument, err) }

func invalidf(format string, a ...any) *connect.Error { return invalid(fmt.Errorf(format, a...)) }

func clipMsg(s string) string {
	if len(s) > 512 {
		s = strings.ToValidUTF8(s[:512], "") + "…"
	}
	return s
}

// connectErr maps panel, tunnel and Kubernetes errors to Connect errors.
// Kubernetes status messages (RBAC refusals, validation errors) are passed
// to the user; everything else becomes "internal error" (logged).
func (s *Service) connectErr(err error) *connect.Error {
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		return cerr
	}
	code := connect.CodeUnknown
	switch {
	case errors.Is(err, context.Canceled):
		code = connect.CodeCanceled
	case errors.Is(err, context.DeadlineExceeded):
		code = connect.CodeDeadlineExceeded
	case errors.Is(err, ErrClusterNotFound):
		code = connect.CodeNotFound
	case errors.Is(err, auth.ErrUnauthenticated):
		code = connect.CodeUnauthenticated
	case errors.Is(err, informers.ErrAccessDenied):
		code = connect.CodePermissionDenied
	case errors.Is(err, informers.ErrInvalidGVR), errors.Is(err, informers.ErrInvalidNamespace),
		errors.Is(err, informers.ErrInvalidName), errors.Is(err, informers.ErrInvalidSelector),
		errors.Is(err, informers.ErrInvalidSecretKey):
		code = connect.CodeInvalidArgument
	case errors.Is(err, informers.ErrUnknownResource), errors.Is(err, informers.ErrSecretKeyMissing):
		code = connect.CodeNotFound
	case errors.Is(err, informers.ErrUnknownKind):
		code = connect.CodeInvalidArgument
	case errors.Is(err, informers.ErrSecretsNotCached):
		code = connect.CodeFailedPrecondition
	case errors.Is(err, informers.ErrTooManyInformers), errors.Is(err, informers.ErrTooManyWatchers),
		errors.Is(err, informers.ErrSlowSubscriber), errors.Is(err, tunnel.ErrTooManyTunnels):
		code = connect.CodeResourceExhausted
	case errors.Is(err, informers.ErrNotSynced), errors.Is(err, informers.ErrClusterStopped),
		errors.Is(err, informers.ErrManagerStopped), errors.Is(err, tunnel.ErrNotConnected),
		errors.Is(err, tunnel.ErrDisconnected), errors.Is(err, tunnel.ErrOpenTimeout), errors.Is(err, tunnel.ErrRejected):
		code = connect.CodeUnavailable
	}
	if code != connect.CodeUnknown {
		return connect.NewError(code, errors.New(clipMsg(err.Error())))
	}
	var st apierrors.APIStatus
	if errors.As(err, &st) {
		msg := clipMsg(st.Status().Message)
		switch {
		case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
			code = connect.CodePermissionDenied
		case apierrors.IsNotFound(err):
			code = connect.CodeNotFound
		case apierrors.IsAlreadyExists(err):
			code = connect.CodeAlreadyExists
		case apierrors.IsConflict(err):
			code = connect.CodeAborted
		case apierrors.IsInvalid(err), apierrors.IsBadRequest(err), apierrors.IsMethodNotSupported(err),
			apierrors.IsNotAcceptable(err), apierrors.IsUnsupportedMediaType(err), apierrors.IsRequestEntityTooLargeError(err):
			code = connect.CodeInvalidArgument
		case apierrors.IsResourceExpired(err), apierrors.IsGone(err):
			code = connect.CodeFailedPrecondition
		case apierrors.IsTimeout(err), apierrors.IsServerTimeout(err):
			code = connect.CodeDeadlineExceeded
		case apierrors.IsTooManyRequests(err):
			code = connect.CodeResourceExhausted
		case apierrors.IsServiceUnavailable(err):
			code = connect.CodeUnavailable
		default:
			code = connect.CodeInternal
		}
		if msg == "" {
			msg = strings.ToLower(code.String())
		}
		return connect.NewError(code, errors.New(msg))
	}
	s.log.Error("kubernetes request failed", "err", err)
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

func parseCluster(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id == uuid.Nil || len(s) != 36 {
		return uuid.Nil, invalidf("invalid cluster id")
	}
	return id, nil
}

func gvrFrom(g *apiv1.K8SGroupVersionResource) schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: g.GetGroup(), Version: g.GetVersion(), Resource: g.GetResource()}
}

// cluster checks that the cluster exists and its agent is connected.
func (s *Service) cluster(ctx context.Context, idStr string) (uuid.UUID, ClusterInfo, error) {
	id, err := parseCluster(idStr)
	if err != nil {
		return uuid.Nil, ClusterInfo{}, err
	}
	info, err := s.d.Clusters.Cluster(ctx, id)
	if err != nil {
		return id, ClusterInfo{}, err
	}
	if !s.d.Agents.IsConnected(id) {
		return id, info, connect.NewError(connect.CodeUnavailable, errors.New("the cluster agent is not connected"))
	}
	return id, info, nil
}

// resource validates gvr and namespace, resolves the resource type and
// checks the verbs.
func (s *Service) resource(ctx context.Context, cluster uuid.UUID, gvr schema.GroupVersionResource, ns string, needName bool, verbs ...string) (informers.APIResource, error) {
	if err := informers.ValidateGVR(gvr); err != nil {
		return informers.APIResource{}, err
	}
	if err := informers.ValidateNamespace(ns, true); err != nil {
		return informers.APIResource{}, err
	}
	res, err := s.d.Discovery.Resolve(ctx, cluster, gvr)
	if err != nil {
		return res, err
	}
	switch {
	case !res.Namespaced && ns != "":
		return res, invalidf("%s is cluster-scoped: namespace must be empty", gvr.Resource)
	case res.Namespaced && needName && ns == "":
		return res, invalidf("%s is namespaced: namespace required", gvr.Resource)
	}
	for _, v := range verbs {
		if !res.HasVerb(v) {
			return res, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s does not support %s", gvr.Resource, v))
		}
	}
	return res, nil
}

func (s *Service) writable(info ClusterInfo) error {
	if info.ReadOnly {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("the cluster is imported read-only (agent mode readonly)"))
	}
	return nil
}

func (s *Service) timeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, s.cfg.RequestTimeout.Duration)
}

func isNamespaceGVR(gvr schema.GroupVersionResource) bool {
	return gvr.Group == "" && gvr.Resource == "namespaces"
}
