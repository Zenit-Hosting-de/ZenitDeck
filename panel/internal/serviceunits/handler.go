package serviceunits

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/streams"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

const (
	auditWriteTimeout = 5 * time.Second
	maxUnitDescLen    = 1024
	maxUnitStateLen   = 64
)

// Gateway is the part of the agent gateway used by the handler.
type Gateway interface {
	Capabilities(agentID uuid.UUID) (*agentv1.Capabilities, bool)
	Execute(ctx context.Context, r gateway.Request) (*agentv1.ActionResult, error)
}

var _ Gateway = (*gateway.Gateway)(nil)

// FrameStream is the receiving side of an open data stream.
type FrameStream interface {
	Recv() (*agentv1.StreamFrame, error)
	Close()
}

// StreamOpener opens data streams to agents.
type StreamOpener interface {
	Open(ctx context.Context, r streams.OpenRequest) (FrameStream, error)
}

// BrokerOpener adapts a *streams.Broker to StreamOpener.
type BrokerOpener struct{ Broker *streams.Broker }

// Open implements StreamOpener.
func (o BrokerOpener) Open(ctx context.Context, r streams.OpenRequest) (FrameStream, error) {
	s, err := o.Broker.Open(ctx, r)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Auditor writes audit entries (*audit.Logger implements it).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
}

var _ Auditor = (*audit.Logger)(nil)

// Handler implements apiv1connect.ServiceUnitServiceHandler.
type Handler struct {
	gw      Gateway
	streams StreamOpener
	signer  streams.EnvelopeSigner
	audit   Auditor
	log     *slog.Logger
	cfg     Config
	now     func() time.Time
	metrics *telemetry.Metrics
}

var _ apiv1connect.ServiceUnitServiceHandler = (*Handler)(nil)

// NewHandler returns the handler. signer signs the journal_follow
// authorization of log streams (keystore.Signer).
func NewHandler(gw Gateway, so StreamOpener, signer streams.EnvelopeSigner, al Auditor, log *slog.Logger, cfg Config) (*Handler, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if gw == nil || so == nil || signer == nil || al == nil {
		return nil, errors.New("serviceunits: missing dependency")
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Handler{gw: gw, streams: so, signer: signer, audit: al, log: log, cfg: cfg, now: time.Now,
		metrics: telemetry.Discard(nil)}, nil
}

// SetMetrics sets the metrics that record zenitdeck_service_control_total
// (call before the handler serves requests).
func (h *Handler) SetMetrics(m *telemetry.Metrics) { h.metrics = telemetry.Discard(m) }

// Audit actions.
const (
	ActionControl = "service.control"
	ActionFollow  = "journal.follow"
	ActionQuery   = "service.journal.query"
)

// ListUnits returns the loaded units matching the filters.
func (h *Handler) ListUnits(ctx context.Context, req *connect.Request[apiv1.ListUnitsRequest]) (*connect.Response[apiv1.ListUnitsResponse], error) {
	id, err := parseServerID(req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	if err := ValidatePatterns(req.Msg.GetPatterns()); err != nil {
		return nil, invalid(err)
	}
	if err := ValidateStates(req.Msg.GetStates()); err != nil {
		return nil, invalid(err)
	}
	if err := h.checkCapability(id); err != nil {
		return nil, err
	}
	res, err := h.execute(ctx, id, "", h.cfg.ActionTimeout.Duration, func(e *agentv1.ActionEnvelope) {
		e.Action = &agentv1.ActionEnvelope_Service{Service: &agentv1.ServiceAction{Op: &agentv1.ServiceAction_List{
			List: &agentv1.ListUnits{Patterns: req.Msg.GetPatterns(), States: req.Msg.GetStates()},
		}}}
	})
	if err != nil {
		return nil, err
	}
	list := res.GetUnits()
	if list == nil {
		return nil, h.unexpected("list units", res)
	}
	return connect.NewResponse(&apiv1.ListUnitsResponse{Units: sanitizeUnits(list.GetUnits())}), nil
}

// GetUnit returns the details of a single unit.
func (h *Handler) GetUnit(ctx context.Context, req *connect.Request[apiv1.GetUnitRequest]) (*connect.Response[apiv1.GetUnitResponse], error) {
	id, err := parseServerID(req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	unit := req.Msg.GetUnit()
	if err := ValidateUnitName(unit); err != nil {
		return nil, invalid(err)
	}
	if err := h.checkCapability(id); err != nil {
		return nil, err
	}
	res, err := h.execute(ctx, id, "", h.cfg.ActionTimeout.Duration, func(e *agentv1.ActionEnvelope) {
		e.Action = &agentv1.ActionEnvelope_Service{Service: &agentv1.ServiceAction{Op: &agentv1.ServiceAction_Status{
			Status: &agentv1.UnitStatus{Unit: unit},
		}}}
	})
	if err != nil {
		return nil, err
	}
	if res.GetUnit() == nil {
		return nil, h.unexpected("unit status", res)
	}
	return connect.NewResponse(&apiv1.GetUnitResponse{Unit: sanitizeUnit(res.GetUnit())}), nil
}

// ControlUnit starts, stops, restarts, reloads, enables or disables a unit.
// The call is audited with its result.
func (h *Handler) ControlUnit(ctx context.Context, req *connect.Request[apiv1.ControlUnitRequest]) (*connect.Response[apiv1.ControlUnitResponse], error) {
	id, err := parseServerID(req.Msg.GetServerId())
	if err != nil {
		return nil, err
	}
	unit, op := req.Msg.GetUnit(), req.Msg.GetOp()
	if err := ValidateUnitName(unit); err != nil {
		return nil, invalid(err)
	}
	if err := ValidateOperation(op); err != nil {
		return nil, invalid(err)
	}
	p, _ := auth.PrincipalFrom(ctx)
	auditID := uuid.NewString()
	entry := actorEntry(ctx, p, ActionControl)
	entry.TargetKind, entry.TargetID = "server", id.String()
	entry.Details = map[string]any{"unit": unit, "op": opName(op), "audit_id": auditID}

	res, err := func() (*agentv1.ActionResult, error) {
		if err := h.checkCapability(id); err != nil {
			return nil, err
		}
		return h.execute(ctx, id, auditID, h.cfg.ControlTimeout.Duration, func(e *agentv1.ActionEnvelope) {
			e.Action = &agentv1.ActionEnvelope_Service{Service: &agentv1.ServiceAction{Op: &agentv1.ServiceAction_Control{
				Control: &agentv1.ControlUnit{Unit: unit, Op: op},
			}}}
		})
	}()
	if err == nil && res.GetUnit() == nil {
		err = h.unexpected("control unit", res)
	}
	if err != nil {
		h.metrics.ServiceControl.WithLabelValues(opName(op), telemetry.ResultError).Inc()
		entry.Result, entry.Error = audit.ResultError, errorMessage(err)
		if aerr := h.writeAuditContext(ctx, entry); aerr != nil {
			h.log.Error("audit service control", "err", aerr, "server_id", id, "unit", textutil.Clean(unit, MaxUnitNameLen))
			return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
		}
		return nil, err
	}
	u := sanitizeUnit(res.GetUnit())
	h.metrics.ServiceControl.WithLabelValues(opName(op), telemetry.ResultOK).Inc()
	entry.Details["active_state"] = u.GetActiveState()
	entry.Details["unit_file_state"] = u.GetUnitFileState()
	if err := h.writeAuditContext(ctx, entry); err != nil {
		// Fail closed: never report success without persisting the audit record.
		h.log.Error("audit service control", "err", err, "server_id", id, "unit", textutil.Clean(unit, MaxUnitNameLen))
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	return connect.NewResponse(&apiv1.ControlUnitResponse{Unit: u}), nil
}

// QueryJournal reads a bounded range of journal entries.
func (h *Handler) QueryJournal(ctx context.Context, req *connect.Request[apiv1.QueryJournalRequest]) (*connect.Response[apiv1.QueryJournalResponse], error) {
	m := req.Msg
	id, err := parseServerID(m.GetServerId())
	if err != nil {
		return nil, err
	}
	if err := validateJournalFilter(m.GetUnit(), m.MaxPriority, m.GetGrep()); err != nil {
		return nil, invalid(err)
	}
	if err := validateCursor(m.GetCursor()); err != nil {
		return nil, invalid(err)
	}
	if err := validateRange(m.GetSince(), m.GetUntil()); err != nil {
		return nil, invalid(err)
	}
	limit := m.GetLimit()
	if limit == 0 {
		limit = h.cfg.JournalDefaultLimit
	}
	if limit > h.cfg.JournalMaxLimit {
		return nil, invalid(errors.New("limit exceeds the maximum"))
	}
	p, _ := auth.PrincipalFrom(ctx)
	auditID := uuid.NewString()
	entry := actorEntry(ctx, p, ActionQuery)
	entry.TargetKind, entry.TargetID = "server", id.String()
	entry.Details = map[string]any{"unit": m.GetUnit(), "limit": limit, "audit_id": auditID}
	if m.MaxPriority != nil {
		entry.Details["max_priority"] = m.GetMaxPriority()
	}
	if m.GetGrep() != "" {
		entry.Details["grep"] = m.GetGrep()
	}
	if m.GetSince() != nil {
		entry.Details["since"] = m.GetSince().AsTime().UTC().Format(time.RFC3339)
	}
	if m.GetUntil() != nil {
		entry.Details["until"] = m.GetUntil().AsTime().UTC().Format(time.RFC3339)
	}
	if m.GetBootCurrent() {
		entry.Details["boot_current"] = true
	}
	q := &agentv1.JournalQuery{
		Unit: m.GetUnit(), Since: m.GetSince(), Until: m.GetUntil(), Limit: limit,
		MaxPriority: m.MaxPriority, Grep: m.GetGrep(), Cursor: m.GetCursor(), BootCurrent: m.GetBootCurrent(),
	}
	res, err := func() (*agentv1.ActionResult, error) {
		if err := h.checkCapability(id); err != nil {
			return nil, err
		}
		return h.execute(ctx, id, auditID, h.cfg.ActionTimeout.Duration, func(e *agentv1.ActionEnvelope) {
			e.Action = &agentv1.ActionEnvelope_Journal{Journal: q}
		})
	}()
	j := res.GetJournal()
	if err == nil && j == nil {
		err = h.unexpected("journal query", res)
	}
	if err != nil {
		entry.Result, entry.Error = audit.ResultError, errorMessage(err)
		h.writeAudit(ctx, entry)
		return nil, err
	}
	entry.Details["entries"] = len(j.GetEntries())
	if err := h.writeAuditContext(ctx, entry); err != nil {
		// Do not hand out journal content without an audit record.
		h.log.Error("audit journal query", "err", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	return connect.NewResponse(&apiv1.QueryJournalResponse{
		Entries: j.GetEntries(), NextCursor: j.GetNextCursor(), Truncated: j.GetTruncated(),
	}), nil
}

// FollowJournal opens a LOG_FOLLOW data stream to the agent and forwards the
// journal entries until the client cancels or the stream ends. Opening is
// audited with its result.
func (h *Handler) FollowJournal(ctx context.Context, req *connect.Request[apiv1.FollowJournalRequest], out *connect.ServerStream[apiv1.FollowJournalResponse]) error {
	m := req.Msg
	id, err := parseServerID(m.GetServerId())
	if err != nil {
		return err
	}
	if err := validateJournalFilter(m.GetUnit(), m.MaxPriority, m.GetGrep()); err != nil {
		return invalid(err)
	}
	if m.GetBacklog() > h.cfg.FollowMaxBacklog {
		return invalid(errors.New("backlog exceeds the maximum"))
	}
	p, _ := auth.PrincipalFrom(ctx)
	auditID := uuid.NewString()
	entry := actorEntry(ctx, p, ActionFollow)
	entry.TargetKind, entry.TargetID = "server", id.String()
	entry.Details = map[string]any{"unit": m.GetUnit(), "audit_id": auditID}
	if m.MaxPriority != nil {
		entry.Details["max_priority"] = m.GetMaxPriority()
	}
	if m.GetGrep() != "" {
		entry.Details["grep"] = m.GetGrep()
	}

	st, err := h.openFollow(ctx, id, p, auditID, m)
	if err != nil {
		entry.Result, entry.Error = audit.ResultError, errorMessage(err)
		h.writeAudit(ctx, entry)
		return err
	}
	defer st.Close()
	if err := h.writeAuditContext(ctx, entry); err != nil {
		// Do not stream without an audit record.
		h.log.Error("audit journal follow", "err", err)
		return connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}

	// Recv blocks; closing the stream on client cancellation unblocks it.
	stop := context.AfterFunc(ctx, st.Close)
	defer stop()
	for {
		f, err := st.Recv()
		if err != nil {
			return streamEndError(ctx, err)
		}
		switch fr := f.Frame.(type) {
		case *agentv1.StreamFrame_Journal:
			if len(fr.Journal.GetEntries()) == 0 && fr.Journal.GetDropped() == 0 {
				continue
			}
			if err := out.Send(&apiv1.FollowJournalResponse{Entries: fr.Journal.GetEntries(), Dropped: fr.Journal.GetDropped()}); err != nil {
				return err
			}
		case *agentv1.StreamFrame_Close:
			if msg := textutil.Clean(fr.Close.GetError(), 512); msg != "" {
				return connect.NewError(connect.CodeAborted, errors.New("agent ended the log stream: "+msg))
			}
			return nil
		default:
			// Hello, data and resize frames are not part of LOG_FOLLOW; ignore.
		}
	}
}

func (h *Handler) openFollow(ctx context.Context, id uuid.UUID, p auth.Principal, auditID string, m *apiv1.FollowJournalRequest) (FrameStream, error) {
	if err := h.checkCapability(id); err != nil {
		return nil, err
	}
	follow := &agentv1.JournalFollow{Unit: m.GetUnit(), MaxPriority: m.MaxPriority, Grep: m.GetGrep(), Backlog: m.GetBacklog()}
	signed, actionID, err := streams.Authorize(h.signer, streams.Authorization{
		AgentID: id, RequestedBy: p.Username, AuditID: auditID, TTL: h.cfg.AuthorizationTTL.Duration,
		Set: func(e *agentv1.ActionEnvelope) {
			e.Action = &agentv1.ActionEnvelope_JournalFollow{JournalFollow: follow}
		},
	}, h.now())
	if err != nil {
		h.log.Error("sign journal follow", "err", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	user := p.UserID.String()
	if p.UserID == uuid.Nil {
		user = p.Username
	}
	st, err := h.streams.Open(ctx, streams.OpenRequest{
		AgentID: id, User: user, Purpose: agentv1.StreamPurpose_STREAM_PURPOSE_LOG_FOLLOW,
		Authorization: signed, ActionID: actionID,
	})
	if err != nil {
		return nil, mapStreamError(err)
	}
	return st, nil
}

// ---------------------------------------------------------------------------

func (h *Handler) checkCapability(id uuid.UUID) error {
	caps, ok := h.gw.Capabilities(id)
	if !ok {
		return connect.NewError(connect.CodeUnavailable, errors.New("server is not connected"))
	}
	if !caps.GetServices() {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("service management is disabled by the server's local agent policy"))
	}
	return nil
}

// execute runs an action and maps gateway errors and non-OK results.
func (h *Handler) execute(ctx context.Context, id uuid.UUID, auditID string, timeout time.Duration, set func(*agentv1.ActionEnvelope)) (*agentv1.ActionResult, error) {
	p, _ := auth.PrincipalFrom(ctx)
	ectx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := h.gw.Execute(ectx, gateway.Request{AgentID: id, RequestedBy: p.Username, AuditID: auditID, Set: set})
	if err != nil {
		return nil, mapGatewayError(err)
	}
	if err := mapResult(res); err != nil {
		return nil, err
	}
	return res, nil
}

func (h *Handler) unexpected(what string, res *agentv1.ActionResult) error {
	h.log.Error("unexpected agent result", "action", what, "result", res.GetResult())
	return connect.NewError(connect.CodeInternal, errors.New("unexpected answer from agent"))
}

func (h *Handler) writeAuditContext(ctx context.Context, e audit.Entry) error {
	// The request context may already be canceled; the record must still be written.
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditWriteTimeout)
	defer cancel()
	return h.audit.Write(actx, e)
}

func (h *Handler) writeAudit(ctx context.Context, e audit.Entry) {
	if err := h.writeAuditContext(ctx, e); err != nil {
		h.log.Error("audit write", "action", e.Action, "err", err)
	}
}

// Rejection reasons the agent reports in ActionAck.reason
// (agent/internal/actions/verify.go).
const (
	reasonPolicy       = "denied by local policy"
	reasonInvalidParam = "invalid parameters"
	reasonUnsupported  = "unsupported action"
)

// rejectionError maps an agent rejection reason to a Connect error.
func rejectionError(reason string) error {
	reason = textutil.Clean(strings.TrimPrefix(reason, ": "), audit.MaxErrorLen)
	switch {
	case strings.HasPrefix(reason, reasonPolicy):
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("rejected by agent: "+reason))
	case strings.HasPrefix(reason, reasonInvalidParam):
		return connect.NewError(connect.CodeInvalidArgument, errors.New("rejected by agent: "+reason))
	case strings.HasPrefix(reason, reasonUnsupported):
		return connect.NewError(connect.CodeUnimplemented, errors.New("the agent does not support this action (update the agent)"))
	}
	return connect.NewError(connect.CodeFailedPrecondition, errors.New("rejected by agent: "+reason))
}

// mapGatewayError maps gateway.Execute errors to Connect codes.
func mapGatewayError(err error) error {
	switch {
	case errors.Is(err, gateway.ErrNotConnected):
		return connect.NewError(connect.CodeUnavailable, errors.New("server is not connected"))
	case errors.Is(err, gateway.ErrDisconnected):
		return connect.NewError(connect.CodeUnavailable, errors.New("server disconnected before completing the action"))
	case errors.Is(err, gateway.ErrRejected):
		return rejectionError(strings.TrimPrefix(err.Error(), gateway.ErrRejected.Error()))
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("agent did not answer in time"))
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	}
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

// mapResult maps a non-OK ActionResult to a Connect error.
func mapResult(res *agentv1.ActionResult) error {
	switch res.GetStatus() {
	case agentv1.ResultStatus_RESULT_STATUS_OK:
		return nil
	case agentv1.ResultStatus_RESULT_STATUS_CANCELED:
		return connect.NewError(connect.CodeCanceled, errors.New("action canceled on the server"))
	}
	msg := textutil.Clean(res.GetError(), audit.MaxErrorLen)
	lower := strings.ToLower(msg)
	code := connect.CodeUnknown
	switch {
	case strings.Contains(lower, "protected by the local agent configuration"),
		strings.Contains(lower, "could not be resolved for the protected unit check"),
		strings.Contains(lower, "connect to systemd"):
		// Protected unit, or no systemd reachable over D-Bus on the server.
		code = connect.CodeFailedPrecondition
	case strings.Contains(lower, "not found"), strings.Contains(lower, "not loaded"), strings.Contains(lower, "no such unit"):
		code = connect.CodeNotFound
	case strings.Contains(lower, "job did not complete"):
		code = connect.CodeAborted
	case strings.Contains(lower, "invalid"):
		code = connect.CodeInvalidArgument
	}
	if msg == "" {
		msg = "action failed on the server"
	}
	return connect.NewError(code, errors.New(msg))
}

// mapStreamError maps streams.Broker.Open errors to Connect codes.
func mapStreamError(err error) error {
	switch {
	case errors.Is(err, streams.ErrNotConnected), errors.Is(err, streams.ErrAgentGone):
		return connect.NewError(connect.CodeUnavailable, errors.New("server is not connected"))
	case errors.Is(err, streams.ErrOpenTimeout):
		return connect.NewError(connect.CodeUnavailable, errors.New("agent did not open the log stream in time"))
	case errors.Is(err, streams.ErrRejected):
		return rejectionError(strings.TrimPrefix(err.Error(), streams.ErrRejected.Error()))
	case errors.Is(err, streams.ErrLimit):
		return connect.NewError(connect.CodeResourceExhausted, errors.New("too many open live streams"))
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, err)
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	}
	return connect.NewError(connect.CodeInternal, errors.New("cannot open log stream"))
}

// streamEndError maps the end of an open stream to the FollowJournal result.
func streamEndError(ctx context.Context, err error) error {
	switch {
	case ctx.Err() != nil:
		return connect.NewError(connect.CodeCanceled, ctx.Err())
	case errors.Is(err, io.EOF), errors.Is(err, streams.ErrClosed):
		return nil
	case errors.Is(err, streams.ErrIdleTimeout), errors.Is(err, streams.ErrMaxDuration):
		return connect.NewError(connect.CodeDeadlineExceeded, err)
	case errors.Is(err, streams.ErrAgentGone):
		return connect.NewError(connect.CodeUnavailable, errors.New("server disconnected"))
	case errors.Is(err, streams.ErrFrameTooLarge):
		return connect.NewError(connect.CodeResourceExhausted, err)
	}
	return connect.NewError(connect.CodeUnavailable, errors.New("log stream ended unexpectedly"))
}

func invalid(err error) error { return connect.NewError(connect.CodeInvalidArgument, err) }

func parseServerID(s string) (uuid.UUID, error) {
	id, err := uuid.Parse(s)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, invalid(errors.New("invalid server id"))
	}
	return id, nil
}

func opName(op agentv1.UnitOperation) string {
	return strings.ToLower(strings.TrimPrefix(op.String(), "UNIT_OPERATION_"))
}

func errorMessage(err error) string {
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		return textutil.Clean(cerr.Message(), audit.MaxErrorLen)
	}
	return textutil.Clean(err.Error(), audit.MaxErrorLen)
}

// actorEntry prefills an audit entry with the acting user.
func actorEntry(ctx context.Context, p auth.Principal, action string) audit.Entry {
	return audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil},
		Actor:       textutil.Clean(p.Username, audit.MaxFieldLen),
		IP:          textutil.Clean(web.ClientIP(ctx), audit.MaxFieldLen),
		Action:      action,
		Result:      audit.ResultOK,
	}
}

func sanitizeUnit(u *agentv1.Unit) *agentv1.Unit {
	if u == nil {
		return nil
	}
	name := textutil.Clean(u.GetName(), MaxUnitNameLen)
	desc := textutil.Clean(u.GetDescription(), maxUnitDescLen)
	load := textutil.Clean(u.GetLoadState(), maxUnitStateLen)
	active := textutil.Clean(u.GetActiveState(), maxUnitStateLen)
	sub := textutil.Clean(u.GetSubState(), maxUnitStateLen)
	fileState := textutil.Clean(u.GetUnitFileState(), maxUnitStateLen)
	if name == u.Name && desc == u.Description && load == u.LoadState &&
		active == u.ActiveState && sub == u.SubState && fileState == u.UnitFileState {
		return u
	}
	cp := proto.Clone(u).(*agentv1.Unit)
	cp.Name = name
	cp.Description = desc
	cp.LoadState = load
	cp.ActiveState = active
	cp.SubState = sub
	cp.UnitFileState = fileState
	return cp
}

func sanitizeUnits(units []*agentv1.Unit) []*agentv1.Unit {
	if len(units) == 0 {
		return units
	}
	var out []*agentv1.Unit
	for i, u := range units {
		su := sanitizeUnit(u)
		if su != u && out == nil {
			out = make([]*agentv1.Unit, len(units))
			copy(out, units[:i])
		}
		if out != nil {
			out[i] = su
		}
	}
	if out != nil {
		return out
	}
	return units
}
