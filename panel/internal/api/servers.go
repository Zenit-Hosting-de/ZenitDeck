package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/enroll"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// AgentGateway is the subset of the agent gateway used by the API.
type AgentGateway interface {
	IsConnected(agentID uuid.UUID) bool
	Capabilities(agentID uuid.UUID) (*agentv1.Capabilities, bool)
	Disconnect(agentID uuid.UUID, reason string)
	Execute(ctx context.Context, r gateway.Request) (*agentv1.ActionResult, error)
	Clock(agentID uuid.UUID) (gateway.ClockStatus, bool)
}

var _ AgentGateway = (*gateway.Gateway)(nil)

// TargetJobCanceler cancels the queued jobs of a target (*jobs.Engine).
type TargetJobCanceler interface {
	CancelQueuedForTarget(ctx context.Context, db sqlc.DBTX, targetKind, targetID, by, reason string) ([]uuid.UUID, error)
	CanceledQueued(ids []uuid.UUID, reason string)
}

// jobCancelReason is the error of jobs canceled because their server was deleted.
const jobCancelReason = "server deleted"

// ServerOptions configures the ServerHandler.
type ServerOptions struct {
	// OnDeleted is called after a server was deleted (e.g. to drop cached live data).
	OnDeleted func(serverID uuid.UUID)
	// Jobs cancels the queued jobs (scheduled installs, refreshes, reboots)
	// of a deleted server in the delete transaction; nil: not canceled.
	Jobs TargetJobCanceler
	// PingTimeout bounds a PingServer round trip.
	PingTimeout time.Duration
	// FreshMFAWindow is how recent the last second factor verification must be for
	// dangerous actions such as deleting a server.
	FreshMFAWindow time.Duration
	// RenewalFraction and RenewalSlack are the renewal policy of agent
	// certificates (gateway.Options); they only derive renewal_due_at.
	RenewalFraction float64
	RenewalSlack    time.Duration
}

// Bounds of ListServerEvents.
const (
	defaultEventsLimit = 50
	maxEventsLimit     = 1000
)

// ServerHandler implements apiv1connect.ServerServiceHandler.
type ServerHandler struct {
	pool   *pgxpool.Pool
	q      *sqlc.Queries
	enroll *enroll.Service
	gw     AgentGateway
	audit  *audit.Logger
	log    *slog.Logger
	opts   ServerOptions
	now    func() time.Time
}

var _ apiv1connect.ServerServiceHandler = (*ServerHandler)(nil)

// NewServerHandler returns the handler.
func NewServerHandler(pool *pgxpool.Pool, es *enroll.Service, gw AgentGateway, al *audit.Logger, log *slog.Logger, opts ServerOptions) *ServerHandler {
	if opts.RenewalFraction <= 0 {
		opts.RenewalFraction = gateway.DefaultRenewalFraction
	}
	return &ServerHandler{pool: pool, q: sqlc.New(pool), enroll: es, gw: gw, audit: al, log: log, opts: opts, now: time.Now}
}

var (
	errNotFound    = connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	errConfirmName = errors.New("confirm_name does not match the server name")
	errFreshMFA    = errors.New("fresh second factor required: verify your TOTP code again")
)

// CreateEnrollToken creates a one-time enrollment token and returns the install command.
func (h *ServerHandler) CreateEnrollToken(ctx context.Context, req *connect.Request[apiv1.CreateEnrollTokenRequest]) (*connect.Response[apiv1.CreateEnrollTokenResponse], error) {
	p := mustPrincipal(ctx)
	entry := actorEntry(ctx, p, "enroll_token.create")
	entry.TargetKind = "enroll_token"
	entry.Details = map[string]any{"name": req.Msg.GetName(), "labels": req.Msg.GetLabels(), "ttl_seconds": req.Msg.GetTtlSeconds()}

	// A re-enrollment token lets whoever uses it take over an existing
	// server record (its id, labels and history): admins only, with a
	// fresh second factor (SECURITY.md 4.1).
	var serverID uuid.UUID
	if sid := req.Msg.GetServerId(); sid != "" {
		var err error
		if serverID, err = parseID(sid); err != nil {
			return nil, err
		}
		entry.Action = "enroll_token.create_reenroll"
		entry.Details["server_id"] = serverID.String()
		if p.Role < auth.RoleAdmin {
			return nil, h.deny(ctx, entry, connect.CodePermissionDenied, errors.New("re-enrollment tokens require the admin role"))
		}
		if !freshMFA(p, h.now(), h.opts.FreshMFAWindow) {
			return nil, h.deny(ctx, entry, connect.CodePermissionDenied, errFreshMFA)
		}
	}

	var tok enroll.Token
	err := pgx.BeginFunc(ctx, h.pool, func(tx pgx.Tx) error {
		var err error
		tok, err = h.enroll.CreateToken(ctx, sqlc.New(tx), enroll.TokenRequest{
			Name: req.Msg.GetName(), Labels: req.Msg.GetLabels(), TTL: time.Duration(req.Msg.GetTtlSeconds()) * time.Second,
			ServerID: serverID, CreatedBy: p.UserID,
		})
		if errors.Is(err, enroll.ErrServerNotFound) {
			return errNotFound
		}
		if err != nil {
			return err
		}
		e := entry
		e.TargetID = tok.ID.String()
		e.Details["expires_at"] = tok.ExpiresAt.UTC().Format(time.RFC3339)
		return h.audit.WriteTx(ctx, tx, e)
	})
	if err != nil {
		return nil, h.writeFailed(ctx, entry, err)
	}
	return connect.NewResponse(&apiv1.CreateEnrollTokenResponse{
		Token:                  tok.Value,
		ExpiresAt:              timestamppb.New(tok.ExpiresAt),
		InstallCommand:         tok.InstallCommand,
		Id:                     tok.ID.String(),
		ReleaseKeyFingerprint:  tok.ReleaseKeyFingerprint,
		VerifiedInstallCommand: tok.VerifiedInstallCommand,
	}), nil
}

// ListEnrollTokens returns the open enrollment tokens (never their value).
func (h *ServerHandler) ListEnrollTokens(ctx context.Context, _ *connect.Request[apiv1.ListEnrollTokensRequest]) (*connect.Response[apiv1.ListEnrollTokensResponse], error) {
	toks, err := h.enroll.ListOpenTokens(ctx, h.q)
	if err != nil {
		return nil, h.internal("list enrollment tokens", err)
	}
	out := make([]*apiv1.EnrollToken, 0, len(toks))
	for _, t := range toks {
		out = append(out, enrollTokenToProto(t))
	}
	return connect.NewResponse(&apiv1.ListEnrollTokensResponse{Tokens: out}), nil
}

func enrollTokenToProto(t enroll.OpenToken) *apiv1.EnrollToken {
	return &apiv1.EnrollToken{
		Id: t.ID.String(), Name: t.Name, Labels: t.Labels, CreatedBy: t.CreatedBy,
		CreatedAt: timestamppb.New(t.CreatedAt), ExpiresAt: timestamppb.New(t.ExpiresAt),
		ServerId: uuidOrEmpty(t.ServerID), ServerName: t.ServerName,
	}
}

func uuidOrEmpty(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}

var errTokenNotFound = connect.NewError(connect.CodeNotFound, enroll.ErrTokenNotFound)

// RevokeEnrollToken deletes an open enrollment token (e.g. one that leaked
// into a ticket) before its TTL runs out. Audited as enroll_token.revoke.
func (h *ServerHandler) RevokeEnrollToken(ctx context.Context, req *connect.Request[apiv1.RevokeEnrollTokenRequest]) (*connect.Response[apiv1.RevokeEnrollTokenResponse], error) {
	id, err := uuid.Parse(req.Msg.GetId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid token id"))
	}
	p := mustPrincipal(ctx)
	entry := actorEntry(ctx, p, "enroll_token.revoke")
	entry.TargetKind, entry.TargetID = "enroll_token", id.String()
	err = pgx.BeginFunc(ctx, h.pool, func(tx pgx.Tx) error {
		row, err := h.enroll.RevokeToken(ctx, sqlc.New(tx), id)
		if err != nil {
			return err
		}
		e := entry
		e.Details = map[string]any{"name": row.Name, "expires_at": row.ExpiresAt.UTC().Format(time.RFC3339)}
		return h.audit.WriteTx(ctx, tx, e)
	})
	if errors.Is(err, enroll.ErrTokenNotFound) {
		return nil, h.writeFailed(ctx, entry, errTokenNotFound)
	}
	if err != nil {
		return nil, h.writeFailed(ctx, entry, err)
	}
	h.log.Info("enrollment token revoked", "token_id", id, "by", p.Username)
	return connect.NewResponse(&apiv1.RevokeEnrollTokenResponse{}), nil
}

// ListServers returns all servers matching the label selector.
func (h *ServerHandler) ListServers(ctx context.Context, req *connect.Request[apiv1.ListServersRequest]) (*connect.Response[apiv1.ListServersResponse], error) {
	selector := req.Msg.GetLabels()
	if err := enroll.ValidateLabels(selector); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	var members map[uuid.UUID]bool
	if cid := req.Msg.GetClusterId(); cid != "" {
		clusterID, err := uuid.Parse(cid)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("cluster_id: invalid id"))
		}
		ids, err := h.q.ListClusterMemberIDs(ctx, clusterID)
		if err != nil {
			return nil, h.internal("list cluster members", err)
		}
		members = make(map[uuid.UUID]bool, len(ids))
		for _, id := range ids {
			members[id] = true
		}
	}
	rows, err := h.q.ListServers(ctx)
	if err != nil {
		return nil, h.internal("list servers", err)
	}
	labelRows, err := h.q.ListServerLabels(ctx)
	if err != nil {
		return nil, h.internal("list server labels", err)
	}
	certRows, err := h.q.ListActiveAgentCerts(ctx)
	if err != nil {
		return nil, h.internal("list agent certificates", err)
	}
	certs := make(map[uuid.UUID]*sqlc.AgentCert, len(certRows))
	for i := range certRows {
		certs[certRows[i].AgentID] = &certRows[i]
	}
	byServer := map[uuid.UUID]map[string]string{}
	for _, l := range labelRows {
		m := byServer[l.ServerID]
		if m == nil {
			m = map[string]string{}
			byServer[l.ServerID] = m
		}
		m[l.Key] = l.Value
	}
	out := make([]*apiv1.Server, 0, len(rows))
	for _, s := range rows {
		if !matchLabels(byServer[s.ID], selector) || (members != nil && !members[s.ID]) {
			continue
		}
		ps, err := h.toProto(s, byServer[s.ID], certs[s.ID])
		if err != nil {
			return nil, h.internal("convert server", err)
		}
		out = append(out, ps)
	}
	return connect.NewResponse(&apiv1.ListServersResponse{Servers: out}), nil
}

// GetServer returns a single server.
func (h *ServerHandler) GetServer(ctx context.Context, req *connect.Request[apiv1.GetServerRequest]) (*connect.Response[apiv1.GetServerResponse], error) {
	id, err := parseID(req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	s, err := h.load(ctx, h.q, id)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.GetServerResponse{Server: s}), nil
}

// UpdateServerLabels replaces all labels of a server.
func (h *ServerHandler) UpdateServerLabels(ctx context.Context, req *connect.Request[apiv1.UpdateServerLabelsRequest]) (*connect.Response[apiv1.UpdateServerLabelsResponse], error) {
	id, err := parseID(req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	labels := req.Msg.GetLabels()
	if err := enroll.ValidateLabels(labels); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	p := mustPrincipal(ctx)
	entry := actorEntry(ctx, p, "server.update_labels")
	entry.TargetKind, entry.TargetID = "server", id.String()
	entry.Details = map[string]any{"labels": labels}

	var out *apiv1.Server
	err = pgx.BeginFunc(ctx, h.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		if _, err := q.GetServer(ctx, id); err != nil {
			return err
		}
		if err := q.DeleteServerLabels(ctx, id); err != nil {
			return err
		}
		for k, v := range labels {
			if err := q.InsertServerLabel(ctx, sqlc.InsertServerLabelParams{ServerID: id, Key: k, Value: v}); err != nil {
				return err
			}
		}
		if err := h.audit.WriteTx(ctx, tx, entry); err != nil {
			return err
		}
		out, err = h.load(ctx, q, id)
		return err
	})
	if err != nil {
		return nil, h.writeFailed(ctx, entry, err)
	}
	return connect.NewResponse(&apiv1.UpdateServerLabelsResponse{Server: out}), nil
}

// DeleteServer revokes all certificates of the server's agent, disconnects it and
// removes the server. confirm_name must equal the server name and the caller must
// have verified the second factor recently.
func (h *ServerHandler) DeleteServer(ctx context.Context, req *connect.Request[apiv1.DeleteServerRequest]) (*connect.Response[apiv1.DeleteServerResponse], error) {
	id, err := parseID(req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	p := mustPrincipal(ctx)
	entry := actorEntry(ctx, p, "server.delete")
	entry.TargetKind, entry.TargetID = "server", id.String()
	entry.Details = map[string]any{"confirm_name": req.Msg.GetConfirmName()}

	if !freshMFA(p, h.now(), h.opts.FreshMFAWindow) {
		entry.Result, entry.Error = audit.ResultDenied, "fresh second factor required"
		if err := h.audit.Write(ctx, entry); err != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("audit failed"))
		}
		return nil, connect.NewError(connect.CodePermissionDenied, errFreshMFA)
	}

	var canceled []uuid.UUID
	err = pgx.BeginFunc(ctx, h.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		s, err := q.GetServer(ctx, id)
		if err != nil {
			return err
		}
		entry.Details["name"] = s.Name
		if req.Msg.GetConfirmName() != s.Name {
			return errConfirmName
		}
		revoked, err := q.RevokeAgentCerts(ctx, id)
		if err != nil {
			return err
		}
		// Pending work of the server (scheduled installs, queued refreshes and
		// reboots) is canceled with it; running jobs fail through the
		// disconnect below.
		if h.opts.Jobs != nil {
			if canceled, err = h.opts.Jobs.CancelQueuedForTarget(ctx, tx, "server", id.String(), p.Username, jobCancelReason); err != nil {
				return err
			}
		}
		if err := q.DeleteServer(ctx, id); err != nil {
			return err
		}
		e := entry
		e.Details["revoked_certs"] = revoked
		e.Details["canceled_jobs"] = len(canceled)
		return h.audit.WriteTx(ctx, tx, e)
	})
	if errors.Is(err, errConfirmName) {
		entry.Result, entry.Error = audit.ResultDenied, errConfirmName.Error()
		if aerr := h.audit.Write(ctx, entry); aerr != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("audit failed"))
		}
		return nil, connect.NewError(connect.CodeFailedPrecondition, errConfirmName)
	}
	if err != nil {
		return nil, h.writeFailed(ctx, entry, err)
	}
	if len(canceled) > 0 {
		h.opts.Jobs.CanceledQueued(canceled, jobCancelReason)
	}
	// Revocation is effective for new connections immediately; close the current one.
	h.gw.Disconnect(id, "server deleted")
	if h.opts.OnDeleted != nil {
		h.opts.OnDeleted(id)
	}
	h.log.Info("server deleted", "server_id", id, "by", p.Username)
	return connect.NewResponse(&apiv1.DeleteServerResponse{}), nil
}

// PingServer sends a signed ping action to the agent and measures the round trip.
func (h *ServerHandler) PingServer(ctx context.Context, req *connect.Request[apiv1.PingServerRequest]) (*connect.Response[apiv1.PingServerResponse], error) {
	id, err := parseID(req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	if _, err := h.q.GetServer(ctx, id); errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound
	} else if err != nil {
		return nil, h.internal("get server", err)
	}
	p := mustPrincipal(ctx)
	entry := actorEntry(ctx, p, "server.ping")
	entry.TargetKind, entry.TargetID = "server", id.String()
	// The audit id travels in the signed envelope, so the agent's journal
	// entry of the action can be matched with the panel's audit record.
	auditID := audit.NewActionID()
	entry.Details = map[string]any{audit.DetailAuditID: auditID}

	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		return nil, h.internal("random", err)
	}
	payload := hex.EncodeToString(nonce)
	pctx, cancel := context.WithTimeout(ctx, h.opts.PingTimeout)
	defer cancel()
	start := time.Now()
	res, err := h.gw.Execute(pctx, gateway.Request{
		AgentID:     id,
		RequestedBy: p.Username,
		AuditID:     auditID,
		Set: func(e *agentv1.ActionEnvelope) {
			e.Action = &agentv1.ActionEnvelope_Ping{Ping: &agentv1.PingAction{Payload: payload}}
		},
	})
	rtt := time.Since(start)
	if err == nil {
		err = checkPingResult(res, payload)
	}
	if err != nil {
		entry.Result, entry.Error = audit.ResultError, err.Error()
		_ = h.audit.Write(ctx, entry)
		return nil, pingError(err)
	}
	ms := uint32(rtt / time.Millisecond)
	entry.Details["round_trip_ms"] = ms
	if err := h.audit.Write(ctx, entry); err != nil {
		h.log.Error("audit ping", "err", err)
	}
	return connect.NewResponse(&apiv1.PingServerResponse{RoundTripMs: ms}), nil
}

// maxAgentErrorLen bounds an agent reported error in API errors and audit records.
const maxAgentErrorLen = 1024

// RevokeAgentCertificates revokes every certificate of the server's agent
// and closes its connection; the server stays listed and can be enrolled
// again with a re-enrollment token. Like DeleteServer it needs the typed
// server name and a fresh second factor. Audited as agent.cert_revoke.
func (h *ServerHandler) RevokeAgentCertificates(ctx context.Context, req *connect.Request[apiv1.RevokeAgentCertificatesRequest]) (*connect.Response[apiv1.RevokeAgentCertificatesResponse], error) {
	id, err := parseID(req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	p := mustPrincipal(ctx)
	entry := actorEntry(ctx, p, "agent.cert_revoke")
	entry.TargetKind, entry.TargetID = "server", id.String()
	entry.Details = map[string]any{"confirm_name": req.Msg.GetConfirmName()}
	if !freshMFA(p, h.now(), h.opts.FreshMFAWindow) {
		return nil, h.deny(ctx, entry, connect.CodePermissionDenied, errFreshMFA)
	}

	var revoked int64
	err = pgx.BeginFunc(ctx, h.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		s, err := q.LockServer(ctx, id)
		if err != nil {
			return err
		}
		entry.Details["name"] = s.Name
		if req.Msg.GetConfirmName() != s.Name {
			return errConfirmName
		}
		if revoked, err = q.RevokeAgentCerts(ctx, id); err != nil {
			return err
		}
		e := entry
		e.Details["revoked"] = revoked
		return h.audit.WriteTx(ctx, tx, e)
	})
	if errors.Is(err, errConfirmName) {
		return nil, h.deny(ctx, entry, connect.CodeFailedPrecondition, errConfirmName)
	}
	if err != nil {
		return nil, h.writeFailed(ctx, entry, err)
	}
	// New connections are refused from now on; close the current one.
	h.gw.Disconnect(id, "agent certificates revoked")
	h.log.Info("agent certificates revoked", "server_id", id, "revoked", revoked, "by", p.Username)
	return connect.NewResponse(&apiv1.RevokeAgentCertificatesResponse{Revoked: uint32(min(revoked, 1<<32-1))}), nil // #nosec G115 -- clamped
}

// ListServerEvents returns the newest stored agent events of a server.
func (h *ServerHandler) ListServerEvents(ctx context.Context, req *connect.Request[apiv1.ListServerEventsRequest]) (*connect.Response[apiv1.ListServerEventsResponse], error) {
	id, err := parseID(req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	if _, err := h.q.GetServer(ctx, id); errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound
	} else if err != nil {
		return nil, h.internal("get server", err)
	}
	limit := req.Msg.GetLimit()
	if limit == 0 {
		limit = defaultEventsLimit
	}
	limit = min(limit, maxEventsLimit)
	rows, err := h.q.ListAgentEvents(ctx, sqlc.ListAgentEventsParams{ServerID: id, Limit: int32(limit)}) // #nosec G115 -- at most maxEventsLimit
	if err != nil {
		return nil, h.internal("list agent events", err)
	}
	out := make([]*apiv1.ServerEvent, 0, len(rows))
	for _, r := range rows {
		out = append(out, eventToProto(r))
	}
	return connect.NewResponse(&apiv1.ListServerEventsResponse{Events: out}), nil
}

// checkPingResult verifies that the agent echoed the payload successfully.
func checkPingResult(res *agentv1.ActionResult, payload string) error {
	if res.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_OK {
		return fmt.Errorf("ping failed on agent: %s %s", res.GetStatus(), textutil.Clean(res.GetError(), maxAgentErrorLen))
	}
	if res.GetPing().GetPayload() != payload {
		return errors.New("ping returned an unexpected payload")
	}
	return nil
}

// pingError maps gateway errors to Connect codes.
func pingError(err error) error {
	switch {
	case errors.Is(err, gateway.ErrNotConnected):
		return connect.NewError(connect.CodeUnavailable, errors.New("server is not connected"))
	case errors.Is(err, gateway.ErrDisconnected):
		return connect.NewError(connect.CodeUnavailable, err)
	case errors.Is(err, gateway.ErrRejected):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("agent did not answer in time"))
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}

// load reads a server with its labels and converts it.
func (h *ServerHandler) load(ctx context.Context, q *sqlc.Queries, id uuid.UUID) (*apiv1.Server, error) {
	s, err := q.GetServer(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, h.internal("get server", err)
	}
	labels, err := q.ListLabelsForServer(ctx, id)
	if err != nil {
		return nil, h.internal("list labels", err)
	}
	var cert *sqlc.AgentCert
	switch c, err := q.ActiveAgentCert(ctx, id); {
	case err == nil:
		cert = &c
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, h.internal("get agent certificate", err)
	}
	out, err := h.toProto(s, labelsToMap(labels), cert)
	if err != nil {
		return nil, h.internal("convert server", err)
	}
	return out, nil
}

func (h *ServerHandler) toProto(s sqlc.Server, labels map[string]string, cert *sqlc.AgentCert) (*apiv1.Server, error) {
	connected := h.gw.IsConnected(s.ID)
	var live *agentv1.Capabilities
	if connected {
		live, _ = h.gw.Capabilities(s.ID)
	}
	out, err := serverToProto(s, labels, connected, live)
	if err != nil {
		return nil, err
	}
	if cert != nil {
		out.Certificate = certificateToProto(*cert, h.opts.RenewalFraction, h.opts.RenewalSlack)
	}
	if clock, ok := h.gw.Clock(s.ID); ok {
		ms := clock.Offset.Milliseconds()
		out.ClockOffsetMs = &ms
		out.ActionsClockOk = clock.ActionsOK
	}
	return out, nil
}

// deny audits a refused request and returns the Connect error.
func (h *ServerHandler) deny(ctx context.Context, e audit.Entry, code connect.Code, reason error) error {
	e.Result, e.Error = audit.ResultDenied, reason.Error()
	if err := h.audit.Write(ctx, e); err != nil {
		return connect.NewError(connect.CodeInternal, errors.New("audit failed"))
	}
	return connect.NewError(code, reason)
}

// writeFailed audits a failed write and maps the error.
func (h *ServerHandler) writeFailed(ctx context.Context, e audit.Entry, err error) error {
	var cerr *connect.Error
	switch {
	case errors.As(err, &cerr):
		e.Result, e.Error = audit.ResultError, cerr.Message()
	case errors.Is(err, pgx.ErrNoRows):
		e.Result, e.Error = audit.ResultError, "not found"
		cerr = errNotFound
	case errors.Is(err, enroll.ErrInvalidRequest):
		e.Result, e.Error = audit.ResultError, err.Error()
		cerr = connect.NewError(connect.CodeInvalidArgument, err)
	default:
		h.log.Error("write failed", "action", e.Action, "err", err)
		e.Result, e.Error = audit.ResultError, "internal error"
		cerr = connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	if aerr := h.audit.Write(ctx, e); aerr != nil {
		h.log.Error("audit failed write", "action", e.Action, "err", aerr)
	}
	return cerr
}

func (h *ServerHandler) internal(what string, err error) error {
	h.log.Error(what, "err", err)
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

// freshMFA reports whether the second factor was verified within window.
func freshMFA(p auth.Principal, now time.Time, window time.Duration) bool {
	return p.FreshMFA(now, window)
}

func parseID(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid server id"))
	}
	return id, nil
}

// mustPrincipal returns the principal set by the auth interceptor. The policy
// guarantees one for every non-public procedure.
func mustPrincipal(ctx context.Context) auth.Principal {
	p, _ := auth.PrincipalFrom(ctx)
	return p
}

// actorEntry prefills an audit entry with the acting user.
func actorEntry(ctx context.Context, p auth.Principal, action string) audit.Entry {
	return audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil},
		Actor:       p.Username,
		IP:          web.ClientIP(ctx),
		Action:      action,
	}
}
