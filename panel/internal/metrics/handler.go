package metrics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// LatestStore is the part of Store used by the handler.
type LatestStore interface {
	Latest(ctx context.Context, serverIDs []uuid.UUID) (map[uuid.UUID]*agentv1.MetricSample, error)
	Range(ctx context.Context, rq RangeQuery) ([]*apiv1.Series, Plan, error)
}

var _ LatestStore = (*Store)(nil)

// Handler implements apiv1connect.MetricsServiceHandler. All procedures are
// read-only; authorization (readonly role) is done by the global auth
// interceptor.
type Handler struct {
	store LatestStore
	hub   *Hub
	cfg   Config
	log   *slog.Logger
}

var _ apiv1connect.MetricsServiceHandler = (*Handler)(nil)

// NewHandler returns the Connect handler.
func NewHandler(store LatestStore, hub *Hub, cfg Config, log *slog.Logger) *Handler {
	return &Handler{store: store, hub: hub, cfg: cfg, log: log}
}

// GetLatest returns the newest sample per requested server (all servers when
// none are given).
func (h *Handler) GetLatest(ctx context.Context, req *connect.Request[apiv1.GetLatestRequest]) (*connect.Response[apiv1.GetLatestResponse], error) {
	ids, err := h.parseIDs(req.Msg.GetServerIds())
	if err != nil {
		return nil, err
	}
	latest, err := h.latest(ctx, ids)
	if err != nil {
		return nil, err
	}
	resp := &apiv1.GetLatestResponse{Latest: make(map[string]*agentv1.MetricSample, len(latest))}
	for id, s := range latest {
		resp.Latest[id.String()] = s
	}
	return connect.NewResponse(resp), nil
}

// latest merges the database view with newer in-memory samples.
func (h *Handler) latest(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]*agentv1.MetricSample, error) {
	latest, err := h.store.Latest(ctx, ids)
	if err != nil {
		h.log.Error("metrics latest", "err", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("cannot load metrics"))
	}
	if h.hub != nil {
		for id, s := range latest {
			if m, ok := h.hub.Latest(id); ok && m.GetTime().AsTime().After(s.GetTime().AsTime()) {
				latest[id] = m
			}
		}
		for _, id := range ids {
			if _, ok := latest[id]; ok {
				continue
			}
			if m, ok := h.hub.Latest(id); ok && time.Since(m.GetTime().AsTime()) <= h.cfg.LatestMaxAge.Duration {
				latest[id] = m
			}
		}
	}
	return latest, nil
}

// QueryRange returns the time series of one server.
func (h *Handler) QueryRange(ctx context.Context, req *connect.Request[apiv1.QueryRangeRequest]) (*connect.Response[apiv1.QueryRangeResponse], error) {
	m := req.Msg
	id, err := uuid.Parse(m.GetServerId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid server_id"))
	}
	rq := RangeQuery{ServerID: id, Fields: m.GetFields(), IncludeDisks: m.GetIncludeDisks(), Step: time.Duration(m.GetStepSeconds()) * time.Second}
	if m.GetFrom() != nil {
		if !m.GetFrom().IsValid() {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid from"))
		}
		rq.From = m.GetFrom().AsTime()
	}
	if m.GetTo() != nil {
		if !m.GetTo().IsValid() {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid to"))
		}
		rq.To = m.GetTo().AsTime()
	}
	if _, err := resolveFields(rq.Fields); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	series, _, err := h.store.Range(ctx, rq)
	switch {
	case errors.Is(err, ErrInvalidRange):
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	case err != nil:
		h.log.Error("metrics range query", "server_id", id, "err", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("cannot load metrics"))
	}
	return connect.NewResponse(&apiv1.QueryRangeResponse{Series: series}), nil
}

// WatchLatest sends the current latest sample of every requested server (all
// servers when none are given) and then every new sample until the client
// disconnects. Updates for clients that cannot keep up are dropped; the next
// sample of the server (one interval later) supersedes them anyway. The
// stream ends when the client disconnects or the panel shuts down (the
// shutdown interceptor of the server cancels ctx and ends it with
// Unavailable, so clients reconnect).
func (h *Handler) WatchLatest(ctx context.Context, req *connect.Request[apiv1.WatchLatestRequest], stream *connect.ServerStream[apiv1.WatchLatestResponse]) error {
	ids, err := h.parseIDs(req.Msg.GetServerIds())
	if err != nil {
		return err
	}
	if h.hub == nil {
		return connect.NewError(connect.CodeUnavailable, errors.New("metrics stream unavailable"))
	}
	// Subscribe before loading the snapshot so that nothing published in
	// between is lost; duplicates are filtered by time below.
	sub, err := h.hub.TrySubscribe(ids)
	if err != nil {
		return connect.NewError(connect.CodeResourceExhausted, err)
	}
	defer sub.Close()
	// Send the response headers at once: clients (and the browser fetch API)
	// only see the stream as open once headers arrive, which would otherwise
	// wait for the first sample.
	if err := stream.Send(nil); err != nil {
		return err
	}

	snapshot, err := h.latest(ctx, ids)
	if err != nil {
		return err
	}
	sent := make(map[uuid.UUID]time.Time, len(snapshot))
	for id, s := range snapshot {
		if err := stream.Send(&apiv1.WatchLatestResponse{ServerId: id.String(), Sample: s}); err != nil {
			return err
		}
		sent[id] = s.GetTime().AsTime()
	}

	for {
		select {
		case <-ctx.Done():
			if d := sub.Dropped(); d > 0 {
				h.log.Debug("metrics watch dropped updates", "dropped", d)
			}
			return nil
		case u := <-sub.C():
			t := u.Sample.GetTime().AsTime()
			if last, ok := sent[u.ServerID]; ok && !t.After(last) {
				continue
			}
			if err := stream.Send(&apiv1.WatchLatestResponse{ServerId: u.ServerID.String(), Sample: u.Sample}); err != nil {
				return err
			}
			sent[u.ServerID] = t
		}
	}
}

func (h *Handler) parseIDs(raw []string) ([]uuid.UUID, error) {
	if len(raw) > h.cfg.MaxServersPerRequest {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("at most %d server_ids", h.cfg.MaxServersPerRequest))
	}
	ids := make([]uuid.UUID, 0, len(raw))
	seen := make(map[uuid.UUID]bool, len(raw))
	for _, r := range raw {
		id, err := uuid.Parse(r)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid server id %q", textutil.Clean(r, 64)))
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, nil
}
