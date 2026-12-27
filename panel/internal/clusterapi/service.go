// Package clusterapi implements the Connect handlers of LogicalClusterService,
// RolloutService and MaintenanceService (proto/zenitdeck/api/v1/clusters.proto)
// on top of panel/internal/clustertypes, drift, rollout and maintenance.
//
// Access (Policy): reads and WatchRollout read-only; membership, config items,
// drift checks, reconcile, rollouts and maintenance operator; deleting a
// cluster admin (with confirm_name). Rollouts that may reboot servers
// additionally require the admin role and a fresh second factor
// (rollout.reboot_requires_admin). Every state-changing call is audited with
// its result (denied/error included).
package clusterapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/drift"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/maintenance"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/rollout"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// Policy returns the access policy of the three services (merge into
// api.Policy()).
func Policy() map[string]auth.Access {
	ro, op, ad := auth.Access{MinRole: auth.RoleReadonly}, auth.Access{MinRole: auth.RoleOperator}, auth.Access{MinRole: auth.RoleAdmin}
	return map[string]auth.Access{
		apiv1connect.LogicalClusterServiceListClustersProcedure:      ro,
		apiv1connect.LogicalClusterServiceGetClusterProcedure:        ro,
		apiv1connect.LogicalClusterServiceGetClusterHealthProcedure:  ro,
		apiv1connect.LogicalClusterServiceListConfigItemsProcedure:   ro,
		apiv1connect.LogicalClusterServiceGetDriftReportProcedure:    ro,
		apiv1connect.LogicalClusterServiceCreateClusterProcedure:     op,
		apiv1connect.LogicalClusterServiceUpdateClusterProcedure:     op,
		apiv1connect.LogicalClusterServiceDeleteClusterProcedure:     ad,
		apiv1connect.LogicalClusterServiceAddMembersProcedure:        op,
		apiv1connect.LogicalClusterServiceRemoveMembersProcedure:     op,
		apiv1connect.LogicalClusterServiceUpdateMemberRolesProcedure: op,
		apiv1connect.LogicalClusterServicePutConfigItemProcedure:     op,
		apiv1connect.LogicalClusterServiceDeleteConfigItemProcedure:  op,
		apiv1connect.LogicalClusterServiceCheckDriftProcedure:        op,
		apiv1connect.LogicalClusterServiceReconcileProcedure:         op,

		apiv1connect.RolloutServiceListRolloutsProcedure:  ro,
		apiv1connect.RolloutServiceGetRolloutProcedure:    ro,
		apiv1connect.RolloutServiceWatchRolloutProcedure:  ro,
		apiv1connect.RolloutServiceStartRolloutProcedure:  op,
		apiv1connect.RolloutServicePauseRolloutProcedure:  op,
		apiv1connect.RolloutServiceResumeRolloutProcedure: op,
		apiv1connect.RolloutServiceAbortRolloutProcedure:  op,

		apiv1connect.MaintenanceServiceListMaintenanceProcedure:  ro,
		apiv1connect.MaintenanceServiceSetMaintenanceProcedure:   op,
		apiv1connect.MaintenanceServiceClearMaintenanceProcedure: op,
	}
}

// Config is the "clusters" section of the panel configuration.
type Config struct {
	// MaxClusters is the maximum number of logical clusters.
	MaxClusters int `json:"max_clusters"`
	// MaxMembers is the maximum number of members per cluster.
	MaxMembers int `json:"max_members"`
	// MaxDescriptionLength (characters) of a cluster description.
	MaxDescriptionLength int `json:"max_description_length"`
	// MaxConfigBytes is the maximum size of a cluster type configuration.
	MaxConfigBytes int `json:"max_config_bytes"`
	// MetricsMaxAge: older samples are ignored by GetClusterHealth.
	MetricsMaxAge jobs.Duration `json:"metrics_max_age"`
	// DriftStaleAfter: drift reports older than this are flagged stale.
	DriftStaleAfter jobs.Duration `json:"drift_stale_after"`
	// DefaultPageSize / MaxPageSize of ListRollouts.
	DefaultPageSize int `json:"default_page_size"`
	MaxPageSize     int `json:"max_page_size"`
	// FreshMFAWindow is auth.fresh_mfa_window (reboot rollouts); filled by the
	// server construction, not part of the JSON section.
	FreshMFAWindow time.Duration `json:"-"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		MaxClusters:          200,
		MaxMembers:           500,
		MaxDescriptionLength: 1000,
		MaxConfigBytes:       16 << 10,
		MetricsMaxAge:        jobs.Duration{Duration: 2 * time.Minute},
		DriftStaleAfter:      jobs.Duration{Duration: 24 * time.Hour},
		DefaultPageSize:      50,
		MaxPageSize:          200,
		FreshMFAWindow:       5 * time.Minute,
	}
}

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	check := func(ok bool, msg string) {
		if !ok {
			errs = append(errs, errors.New(msg))
		}
	}
	check(c.MaxClusters >= 1 && c.MaxClusters <= 100000, "clusters.max_clusters must be between 1 and 100000")
	check(c.MaxMembers >= 1 && c.MaxMembers <= 100000, "clusters.max_members must be between 1 and 100000")
	check(c.MaxDescriptionLength >= 0 && c.MaxDescriptionLength <= 10000, "clusters.max_description_length must be between 0 and 10000")
	check(c.MaxConfigBytes >= 2 && c.MaxConfigBytes <= 1<<20, "clusters.max_config_bytes must be between 2 and 1048576")
	check(c.MetricsMaxAge.Duration >= time.Second, "clusters.metrics_max_age must be at least 1s")
	check(c.DriftStaleAfter.Duration >= time.Minute, "clusters.drift_stale_after must be at least 1m")
	check(c.MaxPageSize >= 1 && c.MaxPageSize <= 1000, "clusters.max_page_size must be between 1 and 1000")
	check(c.DefaultPageSize >= 1 && c.DefaultPageSize <= c.MaxPageSize, "clusters.default_page_size must be between 1 and max_page_size")
	check(c.FreshMFAWindow > 0, "fresh MFA window must be positive")
	return errors.Join(errs...)
}

// Connectivity reports live agent connections (*gateway.Gateway).
type Connectivity interface {
	IsConnected(id uuid.UUID) bool
}

// JobQueue enqueues jobs (*jobs.Engine).
type JobQueue interface {
	Enqueue(ctx context.Context, db sqlc.DBTX, kind string, payload any, o jobs.EnqueueOptions) (jobs.Record, error)
}

var _ JobQueue = (*jobs.Engine)(nil)

// Auditor writes audit entries (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
	WriteTx(ctx context.Context, tx pgx.Tx, e audit.Entry) error
}

var _ Auditor = (*audit.Logger)(nil)

// Deps are the collaborators of the handlers.
type Deps struct {
	Pool        *pgxpool.Pool
	Jobs        JobQueue
	Drift       *drift.Checker
	Types       *clustertypes.Registry
	Rollouts    *rollout.Manager
	Maintenance *maintenance.Service
	Agents      Connectivity
	Audit       Auditor
	Log         *slog.Logger
}

// Service implements LogicalClusterServiceHandler, RolloutServiceHandler and
// MaintenanceServiceHandler.
type Service struct {
	pool  *pgxpool.Pool
	q     *sqlc.Queries
	d     Deps
	cfg   Config
	log   *slog.Logger
	now   func() time.Time
	rbCfg rollout.Config
}

var (
	_ apiv1connect.LogicalClusterServiceHandler = (*Service)(nil)
	_ apiv1connect.RolloutServiceHandler        = (*Service)(nil)
	_ apiv1connect.MaintenanceServiceHandler    = (*Service)(nil)
)

// New returns the handlers.
func New(d Deps, cfg Config) (*Service, error) {
	if d.Pool == nil || d.Jobs == nil || d.Drift == nil || d.Types == nil || d.Rollouts == nil ||
		d.Maintenance == nil || d.Agents == nil || d.Audit == nil {
		return nil, errors.New("clusterapi: all dependencies are required")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return &Service{pool: d.Pool, q: sqlc.New(d.Pool), d: d, cfg: cfg, log: d.Log, now: time.Now, rbCfg: d.Rollouts.Config()}, nil
}

// --- helpers -----------------------------------------------------------------

func principal(ctx context.Context) auth.Principal {
	p, _ := auth.PrincipalFrom(ctx)
	return p
}

// freshMFACtx checks Principal.FreshMFA and additionally rejects non-dangerous
// API tokens even if a caller constructed a principal with a recent MFAAt.
func freshMFACtx(ctx context.Context, p auth.Principal, now time.Time, window time.Duration) bool {
	if tok, ok := auth.APITokenFrom(ctx); ok && !tok.Dangerous {
		return false
	}
	return p.FreshMFA(now, window)
}

func requireRole(ctx context.Context, minRole auth.Role, msg string) error {
	if principal(ctx).Role < minRole {
		return connect.NewError(connect.CodePermissionDenied, errors.New(msg))
	}
	return nil
}

func actorEntry(ctx context.Context, action, kind, id string) audit.Entry {
	p := principal(ctx)
	return audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil},
		Actor:       p.Username, IP: web.ClientIP(ctx), Action: action, TargetKind: kind,
		TargetID: textutil.Clean(id, audit.MaxFieldLen),
		Details:  map[string]any{}, Result: audit.ResultOK,
	}
}

func rolloutActor(ctx context.Context) rollout.Actor {
	p := principal(ctx)
	return rollout.Actor{UserID: p.UserID, Name: p.Username, IP: web.ClientIP(ctx)}
}

func maintenanceActor(ctx context.Context) maintenance.Actor {
	p := principal(ctx)
	return maintenance.Actor{UserID: p.UserID, Name: p.Username, IP: web.ClientIP(ctx)}
}

func (s *Service) write(ctx context.Context, e audit.Entry) error {
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return s.d.Audit.Write(actx, e)
}

// fail audits a failed request (result error, or denied for client errors)
// and returns err, or CodeInternal if the audit write itself fails (fail closed).
func (s *Service) fail(ctx context.Context, e audit.Entry, err error) error {
	msg := "internal error"
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		msg = cerr.Message()
		switch cerr.Code() {
		case connect.CodeInvalidArgument, connect.CodeNotFound, connect.CodeAlreadyExists,
			connect.CodeFailedPrecondition, connect.CodeAborted, connect.CodePermissionDenied, connect.CodeResourceExhausted:
			e.Result = audit.ResultDenied
		default:
			e.Result = audit.ResultError
		}
	} else {
		e.Result = audit.ResultError
	}
	e.Error = textutil.Clean(msg, audit.MaxErrorLen)
	if aerr := s.write(ctx, e); aerr != nil {
		s.log.Error("audit failed request", "action", e.Action, "err", aerr)
		return connect.NewError(connect.CodeInternal, errors.New("audit failed"))
	}
	return err
}

func (s *Service) internal(what string, err error) error {
	s.log.Error(what, "err", err)
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

func invalid(err error) error { return connect.NewError(connect.CodeInvalidArgument, err) }

func invalidf(format string, args ...any) error { return invalid(fmt.Errorf(format, args...)) }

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

func parseIDs(in []string, what string, maxN int) ([]uuid.UUID, error) {
	if len(in) > maxN {
		return nil, invalidf("at most %d %ss", maxN, what)
	}
	out := make([]uuid.UUID, 0, len(in))
	seen := map[uuid.UUID]bool{}
	for _, s := range in {
		id, err := parseID(s, what)
		if err != nil {
			return nil, err
		}
		if seen[id] {
			return nil, invalidf("duplicate %s %s", what, id)
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

// Same rules as the database checks (migrations/00006_clusters.sql).
var (
	clusterNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	itemNameRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._ -]{0,62}$`)
)

func validateText(s, what string, maxLen int) (string, error) {
	s = strings.TrimSpace(s)
	if !utf8.ValidString(s) {
		return "", invalidf("%s is not valid UTF-8", what)
	}
	if strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) {
		return "", invalidf("%s contains control characters", what)
	}
	if len([]rune(s)) > maxLen {
		return "", invalidf("%s longer than %d characters", what, maxLen)
	}
	return s, nil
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

func tsPtr(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return ts(*t)
}

func (s *Service) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.pool, fn)
}

// rolloutErr maps errors of rollout.Manager (already audited there).
func (s *Service) rolloutErr(what string, err error) error {
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		return cerr
	}
	switch {
	case errors.Is(err, rollout.ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, rollout.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, rollout.ErrConflict):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, rollout.ErrInvalidDefinition):
		s.d.Log.Error(what, "err", err)
		return connect.NewError(connect.CodeFailedPrecondition, rollout.ErrInvalidDefinition)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeCanceled, err)
	}
	return s.internal(what, err)
}
