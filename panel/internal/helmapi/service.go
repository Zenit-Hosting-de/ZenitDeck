// Package helmapi implements the Connect handlers of HelmService
// (proto/zenitdeck/api/v1/helm.proto) on top of panel/internal/k8s/helm.
//
// Access (Policy, SECURITY.md 4.5):
//   - reads (ListRepositories, SearchCharts, GetChart, ListReleases,
//     GetRelease): readonly; GetRelease with include_values requires admin,
//     a fresh second factor (dangerous flag for API tokens), and fail-closed
//     audit logging
//   - repository changes (Add/Update/Delete/RefreshRepository): admin
//   - PlanInstall/PlanUpgrade and the release writes (Install, Upgrade,
//     Rollback, Uninstall): operator; UninstallRelease needs confirm_name
//
// Kubernetes access always impersonates the acting user (helm.TunnelConfigs),
// so Kubernetes RBAC applies on top of the ZenitDeck role. Every
// state-changing call is audited with its result (denied/error included);
// values are audited as hash, size and key paths only.
package helmapi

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
	"google.golang.org/protobuf/types/known/timestamppb"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/helm"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// Policy returns the access policy of HelmService (merge into api.Policy()).
func Policy() map[string]auth.Access {
	ro, op, ad := auth.Access{MinRole: auth.RoleReadonly}, auth.Access{MinRole: auth.RoleOperator}, auth.Access{MinRole: auth.RoleAdmin}
	return map[string]auth.Access{
		apiv1connect.HelmServiceListRepositoriesProcedure:  ro,
		apiv1connect.HelmServiceAddRepositoryProcedure:     ad,
		apiv1connect.HelmServiceUpdateRepositoryProcedure:  ad,
		apiv1connect.HelmServiceDeleteRepositoryProcedure:  ad,
		apiv1connect.HelmServiceRefreshRepositoryProcedure: ad,
		apiv1connect.HelmServiceSearchChartsProcedure:      ro,
		apiv1connect.HelmServiceGetChartProcedure:          ro,
		apiv1connect.HelmServiceListReleasesProcedure:      ro,
		apiv1connect.HelmServiceGetReleaseProcedure:        ro,
		apiv1connect.HelmServicePlanInstallProcedure:       op,
		apiv1connect.HelmServicePlanUpgradeProcedure:       op,
		apiv1connect.HelmServiceInstallReleaseProcedure:    op,
		apiv1connect.HelmServiceUpgradeReleaseProcedure:    op,
		apiv1connect.HelmServiceRollbackReleaseProcedure:   op,
		apiv1connect.HelmServiceUninstallReleaseProcedure:  op,
	}
}

// Audit actions.
const (
	ActionRepoAdd      = "helm.repository.add"
	ActionRepoUpdate   = "helm.repository.update"
	ActionRepoDelete   = "helm.repository.delete"
	ActionRepoRefresh  = "helm.repository.refresh"
	ActionInstall      = "helm.release.install"
	ActionUpgrade      = "helm.release.upgrade"
	ActionRollback     = "helm.release.rollback"
	ActionUninstall    = "helm.release.uninstall"
	ActionValuesRead   = "helm.release.values_read"
	defaultSearchLimit = 100
	maxSearchLimit     = 500
	maxQueryLen        = 200
)

// Auditor writes audit entries (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
	WriteTx(ctx context.Context, tx pgx.Tx, e audit.Entry) error
}

const defaultFreshMFAWindow = 10 * time.Minute

// Deps are the collaborators.
type Deps struct {
	Pool  *pgxpool.Pool
	Audit Auditor
	Helm  *helm.Service
	Jobs  helm.Engine
	// FreshMFAWindow is auth.fresh_mfa_window for GetRelease(include_values=true).
	// Zero defaults to 10m so callers that do not pass it still enforce fresh MFA.
	FreshMFAWindow time.Duration
	// Now returns the current time (tests; nil means time.Now).
	Now func() time.Time
	Log *slog.Logger
}

// Service implements apiv1connect.HelmServiceHandler.
type Service struct {
	d              Deps
	freshMFAWindow time.Duration
	now            func() time.Time
	log            *slog.Logger
}

var _ apiv1connect.HelmServiceHandler = (*Service)(nil)

// New returns the handlers.
func New(d Deps) (*Service, error) {
	if d.Pool == nil || d.Audit == nil || d.Helm == nil || d.Jobs == nil {
		return nil, errors.New("helmapi: all dependencies are required")
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	window := d.FreshMFAWindow
	if window <= 0 {
		window = defaultFreshMFAWindow
	}
	now := d.Now
	if now == nil {
		now = time.Now
	}
	return &Service{d: d, freshMFAWindow: window, now: now, log: d.Log}, nil
}

// --- helpers -----------------------------------------------------------------------

func principal(ctx context.Context) auth.Principal {
	p, _ := auth.PrincipalFrom(ctx)
	return p
}

func helmUser(ctx context.Context) helm.User {
	p := principal(ctx)
	return helm.User{Name: p.Username, Role: p.Role.String()}
}

func actorEntry(ctx context.Context, action, kind, id string) audit.Entry {
	p := principal(ctx)
	return audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil},
		Actor:       p.Username, IP: web.ClientIP(ctx), Action: action, TargetKind: kind, TargetID: id,
		Details: map[string]any{}, Result: audit.ResultOK,
	}
}

func (s *Service) writeAuditErr(ctx context.Context, e audit.Entry) error {
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.d.Audit.Write(actx, e); err != nil {
		s.log.Error("audit", "action", e.Action, "err", err)
		return err
	}
	return nil
}

func (s *Service) writeAudit(ctx context.Context, e audit.Entry) {
	_ = s.writeAuditErr(ctx, e)
}

// fail audits a failed request (denied for client errors, error otherwise)
// and returns err.
func (s *Service) fail(ctx context.Context, e audit.Entry, err error) error {
	e.Result, e.Error = audit.ResultError, "internal error"
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		e.Error = cerr.Message()
		switch cerr.Code() {
		case connect.CodeInvalidArgument, connect.CodeNotFound, connect.CodeAlreadyExists,
			connect.CodeFailedPrecondition, connect.CodePermissionDenied, connect.CodeResourceExhausted:
			e.Result = audit.ResultDenied
		}
	}
	s.writeAudit(ctx, e)
	return err
}

// cleanMsg bounds untrusted error texts (cluster, repositories).
func cleanMsg(err error) string { return textutil.Clean(err.Error(), 1000) }

// toConnect maps errors of panel/internal/k8s/helm, the tunnel, Kubernetes and
// the job engine to Connect errors.
func (s *Service) toConnect(what string, err error) error {
	var cerr *connect.Error
	var dup *jobs.DuplicateError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &cerr):
		return err
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("%s: timed out", what))
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, errors.New("canceled"))
	case errors.Is(err, helm.ErrInvalid), errors.Is(err, helm.ErrConfirm):
		return connect.NewError(connect.CodeInvalidArgument, errors.New(cleanMsg(err)))
	case errors.Is(err, helm.ErrNameTaken):
		return connect.NewError(connect.CodeAlreadyExists, err)
	case errors.As(err, &dup):
		return connect.NewError(connect.CodeAlreadyExists, errors.New("another Helm operation on this release is in progress"))
	case errors.Is(err, helm.ErrTooLarge):
		return connect.NewError(connect.CodeResourceExhausted, errors.New(cleanMsg(err)))
	case errors.Is(err, helm.ErrOCIDisabled), errors.Is(err, helm.ErrNoIndex), errors.Is(err, helm.ErrPlanChanged):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, tunnel.ErrNotConnected), errors.Is(err, tunnel.ErrDisconnected), errors.Is(err, tunnel.ErrOpenTimeout),
		errors.Is(err, tunnel.ErrTooManyTunnels), errors.Is(err, tunnel.ErrRejected):
		return connect.NewError(connect.CodeUnavailable, errors.New(cleanMsg(err)))
	case apierrors.IsForbidden(err):
		return connect.NewError(connect.CodePermissionDenied, errors.New(cleanMsg(err)))
	case helm.IsNotFound(err), apierrors.IsNotFound(err):
		return connect.NewError(connect.CodeNotFound, errors.New(cleanMsg(err)))
	case helm.IsNetworkError(err):
		s.log.Error(what, "err", err)
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s failed: upstream request failed", what))
	case isHelmUserError(err):
		return connect.NewError(connect.CodeFailedPrecondition, errors.New(cleanMsg(err)))
	}
	s.log.Error(what, "err", err)
	return connect.NewError(connect.CodeInternal, fmt.Errorf("%s failed", what))
}

// isHelmUserError recognizes Helm errors caused by the request or the chart
// (rendering, name in use, no deployed release, ...).
func isHelmUserError(err error) bool {
	m := err.Error()
	for _, s := range []string{"cannot re-use a name", "has no deployed releases", "parse error", "execution error",
		"template:", "unable to build kubernetes objects", "values don't meet the specifications", "chart requires kubeVersion",
		"another operation (install/upgrade/rollback) is in progress", "invalid release"} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

func parseID(s, what string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id == uuid.Nil || len(s) != 36 {
		return uuid.Nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid %s", what))
	}
	return id, nil
}

func invalid(msg string) error { return connect.NewError(connect.CodeInvalidArgument, errors.New(msg)) }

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
	if err := fn(tx, sqlc.New(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// cluster checks that a cluster exists; write reports whether the request
// changes it (refused for readonly clusters).
func (s *Service) cluster(ctx context.Context, raw string, write bool) (sqlc.K8sCluster, error) {
	id, err := parseID(raw, "cluster_id")
	if err != nil {
		return sqlc.K8sCluster{}, err
	}
	c, err := sqlc.New(s.d.Pool).GetK8sCluster(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return sqlc.K8sCluster{}, connect.NewError(connect.CodeNotFound, errors.New("cluster not found"))
	} else if err != nil {
		return sqlc.K8sCluster{}, s.toConnect("load cluster", err)
	}
	if write && c.AgentMode == "readonly" {
		return sqlc.K8sCluster{}, connect.NewError(connect.CodeFailedPrecondition, errors.New("the cluster agent runs in readonly mode"))
	}
	return c, nil
}
