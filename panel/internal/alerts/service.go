package alerts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// ChannelTester sends test messages (implemented by *Notifier).
type ChannelTester interface {
	Test(ctx context.Context, channelID uuid.UUID, link string) error
}

// ServiceDeps are the dependencies of the Connect handler.
type ServiceDeps struct {
	Pool   *pgxpool.Pool
	Sealer Sealer
	Audit  Auditor
	// Hub feeds WatchAlerts and receives acknowledgements; required.
	Hub *Hub
	// Tester sends TestChannel messages (the Notifier).
	Tester ChannelTester
	// PublicURL of the panel (link in test messages).
	PublicURL string
	Log       *slog.Logger
}

// Service implements apiv1connect.AlertServiceHandler.
type Service struct {
	q      *sqlc.Queries
	inTx   func(ctx context.Context, fn func(q *sqlc.Queries, tx pgx.Tx) error) error
	sealer Sealer
	audit  Auditor
	hub    *Hub
	tester ChannelTester
	cfg    Config
	public string
	log    *slog.Logger
	now    func() time.Time
}

var _ apiv1connect.AlertServiceHandler = (*Service)(nil)

const (
	defaultPageSize = 50
	maxPageSize     = 200
	maxSilencesList = 500
)

// NewService returns the handler.
func NewService(cfg Config, d ServiceDeps) (*Service, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if d.Pool == nil || d.Sealer == nil || d.Audit == nil || d.Hub == nil || d.Tester == nil || d.Log == nil {
		return nil, errors.New("alerts: incomplete service dependencies")
	}
	pool := d.Pool
	return &Service{
		q: sqlc.New(pool), sealer: d.Sealer, audit: d.Audit, hub: d.Hub, tester: d.Tester, cfg: cfg,
		public: strings.TrimRight(d.PublicURL, "/"), log: d.Log, now: time.Now,
		inTx: func(ctx context.Context, fn func(*sqlc.Queries, pgx.Tx) error) error {
			return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return fn(sqlc.New(tx), tx) })
		},
	}, nil
}

// ---------------------------------------------------------------- rules

// ListRules implements AlertServiceHandler.
func (s *Service) ListRules(ctx context.Context, _ *connect.Request[apiv1.ListAlertRulesRequest]) (*connect.Response[apiv1.ListAlertRulesResponse], error) {
	rows, err := s.q.ListAlertRules(ctx)
	if err != nil {
		return nil, s.internal("list alert rules", err)
	}
	rc, err := s.q.ListAlertRuleChannels(ctx)
	if err != nil {
		return nil, s.internal("list alert rule channels", err)
	}
	chans := map[uuid.UUID][]uuid.UUID{}
	for _, r := range rc {
		chans[r.RuleID] = append(chans[r.RuleID], r.ChannelID)
	}
	resp := &apiv1.ListAlertRulesResponse{}
	for _, row := range rows {
		r, err := ruleFromRow(row, chans[row.ID])
		if err != nil {
			return nil, s.internal("decode alert rule", err)
		}
		resp.Rules = append(resp.Rules, r.Proto())
	}
	return connect.NewResponse(resp), nil
}

// GetRule implements AlertServiceHandler.
func (s *Service) GetRule(ctx context.Context, req *connect.Request[apiv1.GetAlertRuleRequest]) (*connect.Response[apiv1.GetAlertRuleResponse], error) {
	id, err := parseID("rule id", req.Msg.GetId())
	if err != nil {
		return nil, invalid(err)
	}
	r, err := s.loadRule(ctx, s.q, id)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.GetAlertRuleResponse{Rule: r.Proto()}), nil
}

func (s *Service) loadRule(ctx context.Context, q *sqlc.Queries, id uuid.UUID) (Rule, error) {
	row, err := q.GetAlertRule(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Rule{}, errRuleNotFound
	}
	if err != nil {
		return Rule{}, s.internal("get alert rule", err)
	}
	chans, err := q.ListChannelIDsForRule(ctx, id)
	if err != nil {
		return Rule{}, s.internal("list rule channels", err)
	}
	r, err := ruleFromRow(row, chans)
	if err != nil {
		return Rule{}, s.internal("decode alert rule", err)
	}
	return r, nil
}

var (
	errRuleNotFound    = connect.NewError(connect.CodeNotFound, errors.New("alert rule not found"))
	errChannelNotFound = connect.NewError(connect.CodeNotFound, errors.New("alert channel not found"))
	errAlertNotFound   = connect.NewError(connect.CodeNotFound, errors.New("alert not found"))
	errSilenceNotFound = connect.NewError(connect.CodeNotFound, errors.New("silence not found"))
	errServerNotFound  = connect.NewError(connect.CodeNotFound, errors.New("server not found"))
)

func ruleAuditDetails(r Rule) map[string]any {
	scope, _ := json.Marshal(r.Scope)
	cond, _ := json.Marshal(r.Condition)
	chans := make([]string, len(r.ChannelIDs))
	for i, c := range r.ChannelIDs {
		chans[i] = c.String()
	}
	return map[string]any{
		"name": r.Name, "severity": r.Severity, "enabled": r.Enabled, "send_resolved": r.SendResolved,
		"repeat_interval_seconds": int64(r.RepeatInterval / time.Second), "channel_ids": chans,
		"scope": json.RawMessage(scope), "condition": json.RawMessage(cond),
	}
}

// CreateRule implements AlertServiceHandler.
func (s *Service) CreateRule(ctx context.Context, req *connect.Request[apiv1.CreateAlertRuleRequest]) (*connect.Response[apiv1.CreateAlertRuleResponse], error) {
	p := principal(ctx)
	id := newID()
	entry := actorEntry(ctx, p, "alert.rule.create", "alert_rule", id.String())
	r, err := RuleFromProto(req.Msg.GetRule(), s.cfg)
	if err != nil {
		entry.Details = map[string]any{"name": req.Msg.GetRule().GetName()}
		return nil, s.fail(ctx, entry, invalid(err))
	}
	entry.Details = ruleAuditDetails(r)
	var out Rule
	err = s.inTx(ctx, func(q *sqlc.Queries, tx pgx.Tx) error {
		n, err := q.CountAlertRules(ctx)
		if err != nil {
			return err
		}
		if n >= int64(s.cfg.MaxRules) {
			return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("at most %d alert rules", s.cfg.MaxRules))
		}
		if err := s.checkChannels(ctx, q, r.ChannelIDs); err != nil {
			return err
		}
		if err := checkScope(ctx, q, r.Scope); err != nil {
			return err
		}
		if _, err := q.CreateAlertRule(ctx, s.ruleParams(id, r, p.Username)); err != nil {
			return err
		}
		if err := q.InsertAlertRuleChannels(ctx, sqlc.InsertAlertRuleChannelsParams{RuleID: id, ChannelIds: r.ChannelIDs}); err != nil {
			return err
		}
		if out, err = s.loadRule(ctx, q, id); err != nil {
			return err
		}
		return s.audit.WriteTx(ctx, tx, entry)
	})
	if err != nil {
		return nil, s.txFailed(ctx, entry, err)
	}
	return connect.NewResponse(&apiv1.CreateAlertRuleResponse{Rule: out.Proto()}), nil
}

func (s *Service) ruleParams(id uuid.UUID, r Rule, by string) sqlc.CreateAlertRuleParams {
	scope, _ := json.Marshal(r.Scope)
	cond, _ := json.Marshal(r.Condition)
	return sqlc.CreateAlertRuleParams{
		ID: id, Name: r.Name, Description: r.Description, Scope: scope, ConditionKind: r.Condition.Kind(),
		Condition: cond, Severity: r.Severity, RepeatIntervalSeconds: int32(r.RepeatInterval / time.Second),
		Enabled: r.Enabled, SendResolved: r.SendResolved, CreatedBy: by,
	}
}

func (s *Service) checkChannels(ctx context.Context, q *sqlc.Queries, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	n, err := q.CountAlertChannelsByIDs(ctx, ids)
	if err != nil {
		return err
	}
	if n != int64(len(ids)) {
		return invalid(errors.New("unknown channel id"))
	}
	return nil
}

// checkScope rejects a cluster scope naming an unknown logical cluster. A
// cluster deleted later leaves the rule in place; it then matches no server.
func checkScope(ctx context.Context, q *sqlc.Queries, sc Scope) error {
	if sc.Cluster == nil {
		return nil
	}
	if _, err := q.GetLogicalCluster(ctx, sc.Cluster.ID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return invalid(errors.New("scope.cluster.cluster_id: unknown cluster"))
		}
		return err
	}
	return nil
}

// UpdateRule implements AlertServiceHandler.
func (s *Service) UpdateRule(ctx context.Context, req *connect.Request[apiv1.UpdateAlertRuleRequest]) (*connect.Response[apiv1.UpdateAlertRuleResponse], error) {
	p := principal(ctx)
	id, err := parseID("rule id", req.Msg.GetRule().GetId())
	if err != nil {
		return nil, invalid(err)
	}
	entry := actorEntry(ctx, p, "alert.rule.update", "alert_rule", id.String())
	r, err := RuleFromProto(req.Msg.GetRule(), s.cfg)
	if err != nil {
		entry.Details = map[string]any{"name": req.Msg.GetRule().GetName()}
		return nil, s.fail(ctx, entry, invalid(err))
	}
	entry.Details = ruleAuditDetails(r)
	var out Rule
	err = s.inTx(ctx, func(q *sqlc.Queries, tx pgx.Tx) error {
		if err := s.checkChannels(ctx, q, r.ChannelIDs); err != nil {
			return err
		}
		if err := checkScope(ctx, q, r.Scope); err != nil {
			return err
		}
		cp := s.ruleParams(id, r, "")
		_, err := q.UpdateAlertRule(ctx, sqlc.UpdateAlertRuleParams{
			ID: id, Name: cp.Name, Description: cp.Description, Scope: cp.Scope, ConditionKind: cp.ConditionKind,
			Condition: cp.Condition, Severity: cp.Severity, RepeatIntervalSeconds: cp.RepeatIntervalSeconds,
			Enabled: cp.Enabled, SendResolved: cp.SendResolved,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return errRuleNotFound
		}
		if err != nil {
			return err
		}
		if err := q.DeleteAlertRuleChannels(ctx, id); err != nil {
			return err
		}
		if err := q.InsertAlertRuleChannels(ctx, sqlc.InsertAlertRuleChannelsParams{RuleID: id, ChannelIds: r.ChannelIDs}); err != nil {
			return err
		}
		if out, err = s.loadRule(ctx, q, id); err != nil {
			return err
		}
		return s.audit.WriteTx(ctx, tx, entry)
	})
	if err != nil {
		return nil, s.txFailed(ctx, entry, err)
	}
	return connect.NewResponse(&apiv1.UpdateAlertRuleResponse{Rule: out.Proto()}), nil
}

// DeleteRule implements AlertServiceHandler.
func (s *Service) DeleteRule(ctx context.Context, req *connect.Request[apiv1.DeleteAlertRuleRequest]) (*connect.Response[apiv1.DeleteAlertRuleResponse], error) {
	id, err := parseID("rule id", req.Msg.GetId())
	if err != nil {
		return nil, invalid(err)
	}
	entry := actorEntry(ctx, principal(ctx), "alert.rule.delete", "alert_rule", id.String())
	err = s.inTx(ctx, func(q *sqlc.Queries, tx pgx.Tx) error {
		row, err := q.GetAlertRule(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return errRuleNotFound
		}
		if err != nil {
			return err
		}
		entry.Details["name"] = row.Name
		if _, err := q.DeleteAlertRule(ctx, id); err != nil {
			return err
		}
		return s.audit.WriteTx(ctx, tx, entry)
	})
	if err != nil {
		return nil, s.txFailed(ctx, entry, err)
	}
	return connect.NewResponse(&apiv1.DeleteAlertRuleResponse{}), nil
}

// ---------------------------------------------------------------- channels

// ListChannels implements AlertServiceHandler.
func (s *Service) ListChannels(ctx context.Context, _ *connect.Request[apiv1.ListAlertChannelsRequest]) (*connect.Response[apiv1.ListAlertChannelsResponse], error) {
	rows, err := s.q.ListAlertChannels(ctx)
	if err != nil {
		return nil, s.internal("list alert channels", err)
	}
	resp := &apiv1.ListAlertChannelsResponse{}
	for _, row := range rows {
		c, err := channelFromRow(row)
		if err != nil {
			return nil, s.internal("decode alert channel", err)
		}
		resp.Channels = append(resp.Channels, c.Proto())
	}
	return connect.NewResponse(resp), nil
}

// channelAuditDetails never contains the secret.
func channelAuditDetails(c Channel, secretChanged bool) map[string]any {
	d := map[string]any{"name": c.Name, "kind": c.Kind, "enabled": c.Enabled, "secret_changed": secretChanged}
	if c.SMTP != nil {
		d["host"], d["port"], d["security"], d["username"], d["from"], d["to"] = c.SMTP.Host, c.SMTP.Port, c.SMTP.Security, c.SMTP.Username, c.SMTP.From, c.SMTP.To
	}
	if c.Telegram != nil {
		d["chat_id"] = c.Telegram.ChatID
	}
	return d
}

// CreateChannel implements AlertServiceHandler.
func (s *Service) CreateChannel(ctx context.Context, req *connect.Request[apiv1.CreateAlertChannelRequest]) (*connect.Response[apiv1.CreateAlertChannelResponse], error) {
	id := newID()
	entry := actorEntry(ctx, principal(ctx), "alert.channel.create", "alert_channel", id.String())
	c, secret, err := ChannelFromProto(req.Msg.GetChannel(), s.cfg, true)
	if err != nil {
		entry.Details = map[string]any{"name": req.Msg.GetChannel().GetName()}
		return nil, s.fail(ctx, entry, invalid(err))
	}
	entry.Details = channelAuditDetails(c, secret != "")
	cfgJSON, err := c.configJSON()
	if err != nil {
		return nil, s.fail(ctx, entry, s.internal("encode channel config", err))
	}
	var sealed []byte
	if secret != "" {
		if sealed, err = s.sealer.Seal([]byte(secret), secretAAD(id)); err != nil {
			return nil, s.fail(ctx, entry, s.internal("seal channel secret", err))
		}
	}
	var row sqlc.AlertChannel
	err = s.inTx(ctx, func(q *sqlc.Queries, tx pgx.Tx) error {
		n, err := q.CountAlertChannels(ctx)
		if err != nil {
			return err
		}
		if n >= int64(s.cfg.MaxChannels) {
			return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("at most %d alert channels", s.cfg.MaxChannels))
		}
		row, err = q.CreateAlertChannel(ctx, sqlc.CreateAlertChannelParams{
			ID: id, Name: c.Name, Kind: c.Kind, Enabled: c.Enabled, Config: cfgJSON, SecretEnc: sealed,
		})
		if err != nil {
			return err
		}
		return s.audit.WriteTx(ctx, tx, entry)
	})
	if err != nil {
		return nil, s.txFailed(ctx, entry, err)
	}
	out, err := channelFromRow(row)
	if err != nil {
		return nil, s.internal("decode alert channel", err)
	}
	return connect.NewResponse(&apiv1.CreateAlertChannelResponse{Channel: out.Proto()}), nil
}

// UpdateChannel implements AlertServiceHandler.
func (s *Service) UpdateChannel(ctx context.Context, req *connect.Request[apiv1.UpdateAlertChannelRequest]) (*connect.Response[apiv1.UpdateAlertChannelResponse], error) {
	id, err := parseID("channel id", req.Msg.GetChannel().GetId())
	if err != nil {
		return nil, invalid(err)
	}
	entry := actorEntry(ctx, principal(ctx), "alert.channel.update", "alert_channel", id.String())
	c, secret, err := ChannelFromProto(req.Msg.GetChannel(), s.cfg, false)
	if err != nil {
		entry.Details = map[string]any{"name": req.Msg.GetChannel().GetName()}
		return nil, s.fail(ctx, entry, invalid(err))
	}
	entry.Details = channelAuditDetails(c, secret != "")
	cfgJSON, err := c.configJSON()
	if err != nil {
		return nil, s.fail(ctx, entry, s.internal("encode channel config", err))
	}
	var sealed []byte
	if secret != "" {
		if sealed, err = s.sealer.Seal([]byte(secret), secretAAD(id)); err != nil {
			return nil, s.fail(ctx, entry, s.internal("seal channel secret", err))
		}
	}
	var row sqlc.AlertChannel
	err = s.inTx(ctx, func(q *sqlc.Queries, tx pgx.Tx) error {
		cur, err := q.GetAlertChannel(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return errChannelNotFound
		}
		if err != nil {
			return err
		}
		if cur.Kind != c.Kind {
			return invalid(errors.New("the kind of a channel cannot change; create a new channel"))
		}
		if sealed == nil {
			if c.Kind == ChannelSMTP && len(cur.SecretEnc) > 0 {
				old, err := channelFromRow(cur)
				if err != nil {
					return err
				}
				if !sameSMTPDestination(old.SMTP, c.SMTP) {
					// The stored password must not be sent to a server it was
					// not entered for (it is write-only, SECURITY.md 4.5).
					return invalid(errors.New("the SMTP password must be entered again when host, port, security or username change"))
				}
			}
			sealed = cur.SecretEnc
		}
		needSecret := c.Kind != ChannelSMTP || c.SMTP.Username != ""
		if needSecret && len(sealed) == 0 {
			return invalid(errors.New("a secret (password, webhook URL or bot token) is required"))
		}
		if c.Kind == ChannelSMTP && c.SMTP.Username == "" {
			sealed = nil // no authentication: do not keep an unused password
		}
		row, err = q.UpdateAlertChannel(ctx, sqlc.UpdateAlertChannelParams{
			ID: id, Name: c.Name, Enabled: c.Enabled, Config: cfgJSON, SecretEnc: sealed,
		})
		if err != nil {
			return err
		}
		return s.audit.WriteTx(ctx, tx, entry)
	})
	if err != nil {
		return nil, s.txFailed(ctx, entry, err)
	}
	out, err := channelFromRow(row)
	if err != nil {
		return nil, s.internal("decode alert channel", err)
	}
	return connect.NewResponse(&apiv1.UpdateAlertChannelResponse{Channel: out.Proto()}), nil
}

// DeleteChannel implements AlertServiceHandler. Rules lose the channel.
func (s *Service) DeleteChannel(ctx context.Context, req *connect.Request[apiv1.DeleteAlertChannelRequest]) (*connect.Response[apiv1.DeleteAlertChannelResponse], error) {
	id, err := parseID("channel id", req.Msg.GetId())
	if err != nil {
		return nil, invalid(err)
	}
	entry := actorEntry(ctx, principal(ctx), "alert.channel.delete", "alert_channel", id.String())
	err = s.inTx(ctx, func(q *sqlc.Queries, tx pgx.Tx) error {
		cur, err := q.GetAlertChannel(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return errChannelNotFound
		}
		if err != nil {
			return err
		}
		entry.Details["name"], entry.Details["kind"] = cur.Name, cur.Kind
		if _, err := q.DeleteAlertChannel(ctx, id); err != nil {
			return err
		}
		return s.audit.WriteTx(ctx, tx, entry)
	})
	if err != nil {
		return nil, s.txFailed(ctx, entry, err)
	}
	return connect.NewResponse(&apiv1.DeleteAlertChannelResponse{}), nil
}

// TestChannel implements AlertServiceHandler. Delivery errors are reported in
// the response (ok=false), not as RPC errors.
func (s *Service) TestChannel(ctx context.Context, req *connect.Request[apiv1.TestAlertChannelRequest]) (*connect.Response[apiv1.TestAlertChannelResponse], error) {
	id, err := parseID("channel id", req.Msg.GetChannelId())
	if err != nil {
		return nil, invalid(err)
	}
	entry := actorEntry(ctx, principal(ctx), "alert.channel.test", "alert_channel", id.String())
	terr := s.tester.Test(ctx, id, s.public)
	if errors.Is(terr, ErrChannelNotFound) {
		return nil, s.fail(ctx, entry, errChannelNotFound)
	}
	resp := &apiv1.TestAlertChannelResponse{Ok: terr == nil}
	if terr != nil {
		resp.Error = truncateRunes(sanitize(terr.Error(), false), 500)
		entry.Result, entry.Error = audit.ResultError, resp.Error
	}
	if err := s.audit.Write(ctx, entry); err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("audit failed"))
	}
	return connect.NewResponse(resp), nil
}

// ---------------------------------------------------------------- alerts

// ListAlerts implements AlertServiceHandler.
func (s *Service) ListAlerts(ctx context.Context, req *connect.Request[apiv1.ListAlertsRequest]) (*connect.Response[apiv1.ListAlertsResponse], error) {
	m := req.Msg
	p := sqlc.ListAlertsViewParams{States: []string{}, MaxRows: defaultPageSize}
	for _, st := range m.GetStates() {
		var v string
		switch st {
		case apiv1.AlertState_ALERT_STATE_PENDING:
			v = StatePending
		case apiv1.AlertState_ALERT_STATE_FIRING:
			v = StateFiring
		case apiv1.AlertState_ALERT_STATE_RESOLVED:
			v = StateResolved
		default:
			return nil, invalid(errors.New("invalid state"))
		}
		p.States = append(p.States, v)
	}
	if raw := m.GetServerId(); raw != "" {
		id, err := parseID("server id", raw)
		if err != nil {
			return nil, invalid(err)
		}
		p.ServerID = uuid.NullUUID{UUID: id, Valid: true}
	}
	if raw := m.GetRuleId(); raw != "" {
		id, err := parseID("rule id", raw)
		if err != nil {
			return nil, invalid(err)
		}
		p.RuleID = uuid.NullUUID{UUID: id, Valid: true}
	}
	if ps := m.GetPageSize(); ps > 0 {
		if ps > maxPageSize {
			return nil, invalid(fmt.Errorf("page_size must be at most %d", maxPageSize))
		}
		p.MaxRows = int32(ps)
	}
	if tok := m.GetPageToken(); tok != "" {
		t, id, err := decodePageToken(tok)
		if err != nil {
			return nil, invalid(errors.New("invalid page_token"))
		}
		p.BeforeStarted, p.BeforeID = &t, uuid.NullUUID{UUID: id, Valid: true}
	}
	want := int(p.MaxRows)
	p.MaxRows++
	rows, err := s.q.ListAlertsView(ctx, p)
	if err != nil {
		return nil, s.internal("list alerts", err)
	}
	resp := &apiv1.ListAlertsResponse{}
	if len(rows) > want {
		rows = rows[:want]
		last := rows[want-1].Alert
		resp.NextPageToken = encodePageToken(last.StartedAt, last.ID)
	}
	for _, r := range rows {
		resp.Alerts = append(resp.Alerts, AlertProto(r.Alert, r.RuleName, r.ServerName))
	}
	return connect.NewResponse(resp), nil
}

func encodePageToken(t time.Time, id uuid.UUID) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(t.UnixMicro(), 10) + "|" + id.String()))
}

func decodePageToken(tok string) (time.Time, uuid.UUID, error) {
	raw, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		return time.Time{}, uuid.Nil, err
	}
	ts, idStr, ok := strings.Cut(string(raw), "|")
	if !ok {
		return time.Time{}, uuid.Nil, errors.New("malformed")
	}
	us, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return time.Time{}, uuid.Nil, err
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		return time.Time{}, uuid.Nil, err
	}
	return time.UnixMicro(us).UTC(), id, nil
}

// AcknowledgeAlert implements AlertServiceHandler.
func (s *Service) AcknowledgeAlert(ctx context.Context, req *connect.Request[apiv1.AcknowledgeAlertRequest]) (*connect.Response[apiv1.AcknowledgeAlertResponse], error) {
	id, err := parseID("alert id", req.Msg.GetAlertId())
	if err != nil {
		return nil, invalid(err)
	}
	p := principal(ctx)
	entry := actorEntry(ctx, p, "alert.acknowledge", "alert", id.String())
	comment, err := validText("comment", strings.TrimSpace(req.Msg.GetComment()), maxCommentLen, true)
	if err != nil {
		return nil, s.fail(ctx, entry, invalid(err))
	}
	entry.Details["comment"] = comment
	now := s.now()
	var view sqlc.GetAlertViewRow
	err = s.inTx(ctx, func(q *sqlc.Queries, tx pgx.Tx) error {
		n, err := q.AcknowledgeAlert(ctx, sqlc.AcknowledgeAlertParams{
			ID: id, AcknowledgedBy: p.Username, AcknowledgedByUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil},
			AcknowledgedAt: &now, AcknowledgeComment: comment,
		})
		if err != nil {
			return err
		}
		view, err = q.GetAlertView(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return errAlertNotFound
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("alert is resolved or already acknowledged"))
		}
		entry.Details["rule_id"], entry.Details["server_id"] = view.Alert.RuleID.String(), view.Alert.ServerID.String()
		return s.audit.WriteTx(ctx, tx, entry)
	})
	if err != nil {
		return nil, s.txFailed(ctx, entry, err)
	}
	pb := AlertProto(view.Alert, view.RuleName, view.ServerName)
	s.hub.Publish(&apiv1.AlertEvent{Type: apiv1.AlertEventType_ALERT_EVENT_TYPE_ACKNOWLEDGED, Alert: pb, Time: timestamppb.New(now)})
	return connect.NewResponse(&apiv1.AcknowledgeAlertResponse{Alert: pb}), nil
}

// SilenceAlerts implements AlertServiceHandler.
func (s *Service) SilenceAlerts(ctx context.Context, req *connect.Request[apiv1.SilenceAlertsRequest]) (*connect.Response[apiv1.SilenceAlertsResponse], error) {
	m := req.Msg
	p := principal(ctx)
	id := newID()
	entry := actorEntry(ctx, p, "alert.silence.create", "alert_silence", id.String())
	var ruleID, serverID uuid.NullUUID
	if m.GetRuleId() != "" {
		v, err := parseID("rule id", m.GetRuleId())
		if err != nil {
			return nil, invalid(err)
		}
		ruleID = uuid.NullUUID{UUID: v, Valid: true}
		entry.Details["rule_id"] = v.String()
	}
	if m.GetServerId() != "" {
		v, err := parseID("server id", m.GetServerId())
		if err != nil {
			return nil, invalid(err)
		}
		serverID = uuid.NullUUID{UUID: v, Valid: true}
		entry.Details["server_id"] = v.String()
	}
	if !ruleID.Valid && !serverID.Valid {
		return nil, s.fail(ctx, entry, invalid(errors.New("rule_id or server_id is required")))
	}
	now := s.now()
	if m.GetUntil() == nil || !m.GetUntil().IsValid() {
		return nil, s.fail(ctx, entry, invalid(errors.New("until is required")))
	}
	until := m.GetUntil().AsTime()
	if !until.After(now) || until.After(now.Add(s.cfg.MaxSilenceDuration.Duration)) {
		return nil, s.fail(ctx, entry, invalid(fmt.Errorf("until must lie in the future and within %s", s.cfg.MaxSilenceDuration.Duration)))
	}
	entry.Details["until"] = until.UTC().Format(time.RFC3339)
	comment, err := validText("comment", strings.TrimSpace(m.GetComment()), maxCommentLen, true)
	if err != nil {
		return nil, s.fail(ctx, entry, invalid(err))
	}
	entry.Details["comment"] = comment
	var row sqlc.AlertSilence
	err = s.inTx(ctx, func(q *sqlc.Queries, tx pgx.Tx) error {
		if ruleID.Valid {
			if _, err := q.GetAlertRule(ctx, ruleID.UUID); errors.Is(err, pgx.ErrNoRows) {
				return errRuleNotFound
			} else if err != nil {
				return err
			}
		}
		if serverID.Valid {
			if _, err := q.GetServer(ctx, serverID.UUID); errors.Is(err, pgx.ErrNoRows) {
				return errServerNotFound
			} else if err != nil {
				return err
			}
		}
		var err error
		row, err = q.CreateAlertSilence(ctx, sqlc.CreateAlertSilenceParams{
			ID: id, RuleID: ruleID, ServerID: serverID, StartsAt: now, EndsAt: until, Comment: comment,
			CreatedBy: p.Username, CreatedByUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil},
		})
		if err != nil {
			return err
		}
		return s.audit.WriteTx(ctx, tx, entry)
	})
	if err != nil {
		return nil, s.txFailed(ctx, entry, err)
	}
	return connect.NewResponse(&apiv1.SilenceAlertsResponse{Silence: silenceProto(row)}), nil
}

// ListSilences implements AlertServiceHandler.
func (s *Service) ListSilences(ctx context.Context, req *connect.Request[apiv1.ListAlertSilencesRequest]) (*connect.Response[apiv1.ListAlertSilencesResponse], error) {
	rows, err := s.q.ListAlertSilences(ctx, sqlc.ListAlertSilencesParams{
		IncludeExpired: req.Msg.GetIncludeExpired(), Now: s.now(), MaxRows: maxSilencesList,
	})
	if err != nil {
		return nil, s.internal("list silences", err)
	}
	resp := &apiv1.ListAlertSilencesResponse{}
	for _, r := range rows {
		resp.Silences = append(resp.Silences, silenceProto(r))
	}
	return connect.NewResponse(resp), nil
}

// DeleteSilence implements AlertServiceHandler.
func (s *Service) DeleteSilence(ctx context.Context, req *connect.Request[apiv1.DeleteAlertSilenceRequest]) (*connect.Response[apiv1.DeleteAlertSilenceResponse], error) {
	id, err := parseID("silence id", req.Msg.GetId())
	if err != nil {
		return nil, invalid(err)
	}
	entry := actorEntry(ctx, principal(ctx), "alert.silence.delete", "alert_silence", id.String())
	err = s.inTx(ctx, func(q *sqlc.Queries, tx pgx.Tx) error {
		n, err := q.DeleteAlertSilence(ctx, id)
		if err != nil {
			return err
		}
		if n == 0 {
			return errSilenceNotFound
		}
		return s.audit.WriteTx(ctx, tx, entry)
	})
	if err != nil {
		return nil, s.txFailed(ctx, entry, err)
	}
	return connect.NewResponse(&apiv1.DeleteAlertSilenceResponse{}), nil
}

func silenceProto(r sqlc.AlertSilence) *apiv1.AlertSilence {
	pb := &apiv1.AlertSilence{Id: r.ID.String(), StartsAt: timestamppb.New(r.StartsAt), EndsAt: timestamppb.New(r.EndsAt),
		Comment: r.Comment, CreatedBy: r.CreatedBy, CreatedAt: timestamppb.New(r.CreatedAt)}
	if r.RuleID.Valid {
		pb.RuleId = r.RuleID.UUID.String()
	}
	if r.ServerID.Valid {
		pb.ServerId = r.ServerID.UUID.String()
	}
	return pb
}

// WatchAlerts implements AlertServiceHandler.
func (s *Service) WatchAlerts(ctx context.Context, req *connect.Request[apiv1.WatchAlertsRequest], stream *connect.ServerStream[apiv1.AlertEvent]) error {
	var serverID, ruleID string
	if raw := req.Msg.GetServerId(); raw != "" {
		id, err := parseID("server id", raw)
		if err != nil {
			return invalid(err)
		}
		serverID = id.String()
	}
	if raw := req.Msg.GetRuleId(); raw != "" {
		id, err := parseID("rule id", raw)
		if err != nil {
			return invalid(err)
		}
		ruleID = id.String()
	}
	sub := s.hub.Subscribe()
	defer sub.Close()
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-sub.C:
			if !ok {
				return connect.NewError(connect.CodeResourceExhausted, errors.New("alert events were dropped (client too slow); reload and watch again"))
			}
			if (serverID != "" && ev.GetAlert().GetServerId() != serverID) || (ruleID != "" && ev.GetAlert().GetRuleId() != ruleID) {
				continue
			}
			if err := stream.Send(ev); err != nil {
				return err
			}
		}
	}
}

// ---------------------------------------------------------------- helpers

func principal(ctx context.Context) auth.Principal {
	p, _ := auth.PrincipalFrom(ctx)
	return p
}

func actorEntry(ctx context.Context, p auth.Principal, action, kind, id string) audit.Entry {
	return audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: p.UserID, Valid: p.UserID != uuid.Nil},
		Actor:       p.Username, IP: web.ClientIP(ctx), Action: action, TargetKind: kind, TargetID: id,
		Details: map[string]any{}, Result: audit.ResultOK,
	}
}

// fail audits a failed request and returns err.
func (s *Service) fail(ctx context.Context, e audit.Entry, err error) error {
	e.Result = audit.ResultError
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		e.Error = cerr.Message()
	} else {
		e.Error = "internal error"
	}
	if aerr := s.audit.Write(ctx, e); aerr != nil {
		s.log.Error("audit failed request", "action", e.Action, "err", aerr)
	}
	return err
}

// txFailed maps a failed write transaction to an API error and audits it.
func (s *Service) txFailed(ctx context.Context, e audit.Entry, err error) error {
	var cerr *connect.Error
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &cerr):
		return s.fail(ctx, e, cerr)
	case errors.As(err, &pgErr) && pgErr.Code == "23505":
		return s.fail(ctx, e, connect.NewError(connect.CodeAlreadyExists, errors.New("the name is already in use")))
	case errors.As(err, &pgErr) && pgErr.Code == "23503":
		return s.fail(ctx, e, connect.NewError(connect.CodeFailedPrecondition, errors.New("a referenced object does not exist")))
	}
	s.log.Error("alerts write failed", "action", e.Action, "err", err)
	return s.fail(ctx, e, connect.NewError(connect.CodeInternal, errors.New("internal error")))
}

func (s *Service) internal(what string, err error) error {
	s.log.Error(what, "err", err)
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

func invalid(err error) error { return connect.NewError(connect.CodeInvalidArgument, err) }

// sameSMTPDestination reports whether a stored SMTP password may be kept: the
// server and the account it authenticates are unchanged.
func sameSMTPDestination(a, b *SMTPSettings) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Host, b.Host) && a.Port == b.Port && a.Security == b.Security && a.Username == b.Username
}
