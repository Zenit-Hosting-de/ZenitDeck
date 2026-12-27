package metrics

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

type fakeStore struct {
	latest   map[uuid.UUID]*agentv1.MetricSample
	err      error
	gotIDs   []uuid.UUID
	gotRange RangeQuery
	series   []*apiv1.Series
	rangeErr error
}

func (f *fakeStore) Latest(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]*agentv1.MetricSample, error) {
	f.gotIDs = ids
	out := map[uuid.UUID]*agentv1.MetricSample{}
	for id, s := range f.latest {
		if len(ids) == 0 {
			out[id] = s
		}
		for _, w := range ids {
			if w == id {
				out[id] = s
			}
		}
	}
	return out, f.err
}

func (f *fakeStore) Range(_ context.Context, rq RangeQuery) ([]*apiv1.Series, Plan, error) {
	f.gotRange = rq
	return f.series, Plan{}, f.rangeErr
}

func newTestClient(t *testing.T, h *Handler) apiv1connect.MetricsServiceClient {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(apiv1connect.NewMetricsServiceHandler(h))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return apiv1connect.NewMetricsServiceClient(srv.Client(), srv.URL)
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestHandlerGetLatest(t *testing.T) {
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	now := time.Now().Truncate(time.Second)
	fs := &fakeStore{latest: map[uuid.UUID]*agentv1.MetricSample{
		a: {Time: timestamppb.New(now.Add(-20 * time.Second)), CpuPercent: 1},
		b: {Time: timestamppb.New(now.Add(-20 * time.Second)), CpuPercent: 2},
	}}
	hub := NewHub(4)
	hub.Publish(a, &agentv1.MetricSample{Time: timestamppb.New(now), CpuPercent: 10})                       // newer than DB
	hub.Publish(b, &agentv1.MetricSample{Time: timestamppb.New(now.Add(-time.Minute)), CpuPercent: 20})     // older than DB
	hub.Publish(c, &agentv1.MetricSample{Time: timestamppb.New(now.Add(-5 * time.Second)), CpuPercent: 30}) // not yet in DB
	cfg := DefaultConfig()
	cfg.MaxServersPerRequest = 3
	client := newTestClient(t, NewHandler(fs, hub, cfg, discardLogger()))

	tests := []struct {
		name     string
		ids      []string
		wantCode connect.Code
		wantCPU  map[uuid.UUID]float64
	}{
		{"all servers", nil, 0, map[uuid.UUID]float64{a: 10, b: 2}},
		{"selected", []string{a.String(), c.String(), c.String()}, 0, map[uuid.UUID]float64{a: 10, c: 30}},
		{"unknown server", []string{uuid.NewString()}, 0, map[uuid.UUID]float64{}},
		{"invalid id", []string{"nope"}, connect.CodeInvalidArgument, nil},
		{"too many ids", []string{a.String(), b.String(), c.String(), uuid.NewString()}, connect.CodeInvalidArgument, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := client.GetLatest(context.Background(), connect.NewRequest(&apiv1.GetLatestRequest{ServerIds: tt.ids}))
			if tt.wantCode != 0 {
				if connect.CodeOf(err) != tt.wantCode {
					t.Fatalf("err = %v, want %v", err, tt.wantCode)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := resp.Msg.GetLatest()
			if len(got) != len(tt.wantCPU) {
				t.Fatalf("got %d entries, want %d", len(got), len(tt.wantCPU))
			}
			for id, cpu := range tt.wantCPU {
				if got[id.String()].GetCpuPercent() != cpu {
					t.Errorf("%v: cpu %v, want %v", id, got[id.String()].GetCpuPercent(), cpu)
				}
			}
		})
	}

	fs.err = errors.New("db down")
	_, err := client.GetLatest(context.Background(), connect.NewRequest(&apiv1.GetLatestRequest{}))
	if connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("db error: %v", err)
	}
}

func TestHandlerQueryRange(t *testing.T) {
	fs := &fakeStore{series: []*apiv1.Series{{Name: "cpu", Unit: UnitPercent}}}
	client := newTestClient(t, NewHandler(fs, NewHub(1), DefaultConfig(), discardLogger()))
	id := uuid.New()
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name     string
		req      *apiv1.QueryRangeRequest
		rangeErr error
		wantCode connect.Code
	}{
		{"ok", &apiv1.QueryRangeRequest{ServerId: id.String(), From: timestamppb.New(from), To: timestamppb.New(from.Add(time.Hour)), StepSeconds: 60, Fields: []apiv1.MetricField{apiv1.MetricField_METRIC_FIELD_CPU}, IncludeDisks: true}, nil, 0},
		{"defaults", &apiv1.QueryRangeRequest{ServerId: id.String()}, nil, 0},
		{"bad server id", &apiv1.QueryRangeRequest{ServerId: "x"}, nil, connect.CodeInvalidArgument},
		{"bad from", &apiv1.QueryRangeRequest{ServerId: id.String(), From: &timestamppb.Timestamp{Nanos: -1}}, nil, connect.CodeInvalidArgument},
		{"bad to", &apiv1.QueryRangeRequest{ServerId: id.String(), To: &timestamppb.Timestamp{Seconds: 1 << 62}}, nil, connect.CodeInvalidArgument},
		{"unknown field", &apiv1.QueryRangeRequest{ServerId: id.String(), Fields: []apiv1.MetricField{999}}, nil, connect.CodeInvalidArgument},
		{"unspecified field", &apiv1.QueryRangeRequest{ServerId: id.String(), Fields: []apiv1.MetricField{apiv1.MetricField_METRIC_FIELD_UNSPECIFIED}}, nil, connect.CodeInvalidArgument},
		{"invalid range", &apiv1.QueryRangeRequest{ServerId: id.String()}, ErrInvalidRange, connect.CodeInvalidArgument},
		{"db error", &apiv1.QueryRangeRequest{ServerId: id.String()}, errors.New("boom"), connect.CodeInternal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs.rangeErr = tt.rangeErr
			resp, err := client.QueryRange(context.Background(), connect.NewRequest(tt.req))
			if tt.wantCode != 0 {
				if connect.CodeOf(err) != tt.wantCode {
					t.Fatalf("err = %v, want %v", err, tt.wantCode)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(resp.Msg.GetSeries()) != 1 || fs.gotRange.ServerID != id {
				t.Fatalf("unexpected response %v / query %+v", resp.Msg, fs.gotRange)
			}
			if tt.req.StepSeconds > 0 && (fs.gotRange.Step != time.Minute || !fs.gotRange.From.Equal(from) || !fs.gotRange.IncludeDisks) {
				t.Fatalf("query not passed through: %+v", fs.gotRange)
			}
		})
	}
}

func TestHandlerWatchLatest(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	now := time.Now().Truncate(time.Second)
	fs := &fakeStore{latest: map[uuid.UUID]*agentv1.MetricSample{
		a: {Time: timestamppb.New(now.Add(-10 * time.Second)), CpuPercent: 1},
	}}
	hub := NewHub(16)
	client := newTestClient(t, NewHandler(fs, hub, DefaultConfig(), discardLogger()))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := client.WatchLatest(ctx, connect.NewRequest(&apiv1.WatchLatestRequest{ServerIds: []string{a.String()}}))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()

	// 1. snapshot
	if !stream.Receive() {
		t.Fatalf("no snapshot: %v", stream.Err())
	}
	if m := stream.Msg(); m.GetServerId() != a.String() || m.GetSample().GetCpuPercent() != 1 {
		t.Fatalf("snapshot = %v", m)
	}

	// Wait until the handler subscribed, then publish: an update for another
	// server (filtered), an old sample (not newer than the snapshot) and a new one.
	deadline := time.Now().Add(5 * time.Second)
	for hub.Subscribers() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	hub.Publish(b, &agentv1.MetricSample{Time: timestamppb.New(now), CpuPercent: 99})
	hub.Publish(a, &agentv1.MetricSample{Time: timestamppb.New(now.Add(-20 * time.Second)), CpuPercent: 50})
	hub.Publish(a, &agentv1.MetricSample{Time: timestamppb.New(now), CpuPercent: 2})

	if !stream.Receive() {
		t.Fatalf("no update: %v", stream.Err())
	}
	if m := stream.Msg(); m.GetServerId() != a.String() || m.GetSample().GetCpuPercent() != 2 {
		t.Fatalf("update = %v", m)
	}

	cancel()
	deadline = time.Now().Add(5 * time.Second)
	for hub.Subscribers() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if hub.Subscribers() != 0 {
		t.Fatal("subscription not closed after the client disconnected")
	}

	_, err = client.WatchLatest(context.Background(), connect.NewRequest(&apiv1.WatchLatestRequest{ServerIds: []string{"bad"}}))
	if err == nil {
		// Errors of server streams surface on Receive.
		s, _ := client.WatchLatest(context.Background(), connect.NewRequest(&apiv1.WatchLatestRequest{ServerIds: []string{"bad"}}))
		if s.Receive() || connect.CodeOf(s.Err()) != connect.CodeInvalidArgument {
			t.Fatalf("invalid id: %v", s.Err())
		}
	}
}

func TestHandlerWatchLatestLimits(t *testing.T) {
	fs := &fakeStore{}
	t.Run("nil hub returns unavailable", func(t *testing.T) {
		client := newTestClient(t, NewHandler(fs, nil, DefaultConfig(), discardLogger()))
		s, err := client.WatchLatest(context.Background(), connect.NewRequest(&apiv1.WatchLatestRequest{}))
		if err != nil {
			if connect.CodeOf(err) != connect.CodeUnavailable {
				t.Fatalf("err = %v, want unavailable", err)
			}
			return
		}
		defer s.Close()
		if s.Receive() || connect.CodeOf(s.Err()) != connect.CodeUnavailable {
			t.Fatalf("err = %v, want unavailable", s.Err())
		}
	})

	t.Run("subscriber cap returns resource exhausted", func(t *testing.T) {
		hub := NewHubWithMax(4, 1, 10)
		held, err := hub.TrySubscribe(nil)
		if err != nil {
			t.Fatal(err)
		}
		defer held.Close()
		client := newTestClient(t, NewHandler(fs, hub, DefaultConfig(), discardLogger()))
		s, err := client.WatchLatest(context.Background(), connect.NewRequest(&apiv1.WatchLatestRequest{}))
		if err != nil {
			if connect.CodeOf(err) != connect.CodeResourceExhausted {
				t.Fatalf("err = %v, want resource_exhausted", err)
			}
			return
		}
		defer s.Close()
		if s.Receive() || connect.CodeOf(s.Err()) != connect.CodeResourceExhausted {
			t.Fatalf("err = %v, want resource_exhausted", s.Err())
		}
	})
}

func TestHandlerParseIDsSanitizesError(t *testing.T) {
	h := NewHandler(&fakeStore{}, NewHub(1), DefaultConfig(), discardLogger())
	bad := "x\x00\xff" + strings.Repeat("ä", 200)
	_, err := h.parseIDs([]string{bad})
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("err = %v, want invalid_argument", err)
	}
	var ce *connect.Error
	if !errors.As(err, &ce) {
		t.Fatalf("expected *connect.Error, got %T", err)
	}
	msg := ce.Message()
	if !textutil.IsClean(msg) || len(msg) > 128 {
		t.Fatalf("error message not clean/bounded: len=%d %q", len(msg), msg)
	}
}
