package server

import (
	"context"
	"crypto/rand"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// limitsMetrics streams WatchLatest messages: "slow" sends one every
// 150 ms for a second (longer than the test server's header and idle
// timeouts), "big" sends a message beyond the response limit.
type limitsMetrics struct {
	apiv1connect.UnimplementedMetricsServiceHandler
}

func (limitsMetrics) WatchLatest(ctx context.Context, req *connect.Request[apiv1.WatchLatestRequest], st *connect.ServerStream[apiv1.WatchLatestResponse]) error {
	ids := req.Msg.GetServerIds()
	if len(ids) > 0 && ids[0] == "big" {
		// Random text: the limit applies to the compressed message.
		return st.Send(&apiv1.WatchLatestResponse{ServerId: randomText(3 << 20)})
	}
	for i := range 7 {
		if err := st.Send(&apiv1.WatchLatestResponse{ServerId: string(rune('a' + i))}); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	return nil
}

func (limitsMetrics) GetLatest(context.Context, *connect.Request[apiv1.GetLatestRequest]) (*connect.Response[apiv1.GetLatestResponse], error) {
	return connect.NewResponse(&apiv1.GetLatestResponse{}), nil
}

func randomText(n int) string {
	var b strings.Builder
	for b.Len() < n {
		b.WriteString(rand.Text())
	}
	return b.String()
}

// limitsPlaybooks accepts any definition (bulk class).
type limitsPlaybooks struct {
	apiv1connect.UnimplementedPlaybookServiceHandler
}

func (limitsPlaybooks) CreatePlaybook(context.Context, *connect.Request[apiv1.CreatePlaybookRequest]) (*connect.Response[apiv1.CreatePlaybookResponse], error) {
	return connect.NewResponse(&apiv1.CreatePlaybookResponse{}), nil
}

// startLimitsServer serves the fakes like buildHandler wires the services,
// on the public http.Server configuration (HTTP/2 over TLS).
func startLimitsServer(t *testing.T, h config.HTTPConfig) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	path, hd := apiv1connect.NewMetricsServiceHandler(limitsMetrics{}, connectLimits(h, false))
	mux.Handle(path, web.MaxBody(h.MaxBodyBytes, hd))
	path, hd = apiv1connect.NewPlaybookServiceHandler(limitsPlaybooks{}, connectLimits(h, true))
	mux.Handle(path, web.MaxBody(h.MaxLargeBodyBytes, hd))
	ts := httptest.NewUnstartedServer(mux)
	ts.Config = newPublicServer(h, mux, nil, log.New(io.Discard, "", 0))
	ts.EnableHTTP2 = true
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return ts
}

func testHTTPLimits() config.HTTPConfig {
	h := config.Default().HTTP
	h.MaxBodyBytes = 64 << 10
	h.MaxLargeBodyBytes = 512 << 10
	h.MaxResponseBytes = 1 << 20
	h.MaxHeaderBytes = 8 << 10
	h.ReadHeaderTimeout = config.Duration{Duration: 200 * time.Millisecond}
	h.IdleTimeout = config.Duration{Duration: 200 * time.Millisecond}
	return h
}

func TestPublicServerLimits(t *testing.T) {
	h := testHTTPLimits()
	ts := startLimitsServer(t, h)
	hc := ts.Client()
	clients := map[string][]connect.ClientOption{
		"connect-json": {connect.WithProtoJSON()},
		"grpc":         {connect.WithGRPC()},
	}
	for name, opts := range clients {
		t.Run(name, func(t *testing.T) {
			metrics := apiv1connect.NewMetricsServiceClient(hc, ts.URL, opts...)
			playbooks := apiv1connect.NewPlaybookServiceClient(hc, ts.URL, opts...)
			ctx := t.Context()

			// Default class: within and beyond http.max_body_bytes.
			if _, err := metrics.GetLatest(ctx, connect.NewRequest(&apiv1.GetLatestRequest{})); err != nil {
				t.Fatalf("small request: %v", err)
			}
			big := &apiv1.GetLatestRequest{ServerIds: []string{strings.Repeat("a", 100<<10)}}
			if _, err := metrics.GetLatest(ctx, connect.NewRequest(big)); connect.CodeOf(err) != connect.CodeResourceExhausted {
				t.Fatalf("oversized default-class request: got %v, want resource_exhausted", err)
			}
			// Bulk class: the same document passes, beyond max_large_body_bytes it does not.
			def := &apiv1.CreatePlaybookRequest{DefinitionJson: strings.Repeat("a", 100<<10)}
			if _, err := playbooks.CreatePlaybook(ctx, connect.NewRequest(def)); err != nil {
				t.Fatalf("bulk request within max_large_body_bytes: %v", err)
			}
			def.DefinitionJson = strings.Repeat("a", 600<<10)
			if _, err := playbooks.CreatePlaybook(ctx, connect.NewRequest(def)); connect.CodeOf(err) != connect.CodeResourceExhausted {
				t.Fatalf("oversized bulk request: got %v, want resource_exhausted", err)
			}

			// Response beyond http.max_response_bytes.
			st, err := metrics.WatchLatest(ctx, connect.NewRequest(&apiv1.WatchLatestRequest{ServerIds: []string{"big"}}))
			if err != nil {
				t.Fatal(err)
			}
			for st.Receive() {
				t.Fatal("oversized response message was sent")
			}
			if connect.CodeOf(st.Err()) != connect.CodeResourceExhausted {
				t.Fatalf("oversized response: got %v, want resource_exhausted", st.Err())
			}
			_ = st.Close()

			// A server stream outlives read_header_timeout and idle_timeout.
			start := time.Now()
			st, err = metrics.WatchLatest(ctx, connect.NewRequest(&apiv1.WatchLatestRequest{}))
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for st.Receive() {
				n++
			}
			if err := st.Err(); err != nil {
				t.Fatalf("stream ended with %v after %d messages", err, n)
			}
			if n != 7 || time.Since(start) < 4*h.IdleTimeout.Duration {
				t.Fatalf("stream got %d messages in %s", n, time.Since(start))
			}
			_ = st.Close()
		})
	}
}

func TestPublicServerHeaderLimit(t *testing.T) {
	h := testHTTPLimits()
	ts := startLimitsServer(t, h)
	for _, proto := range []string{"HTTP/1.1", "HTTP/2.0"} {
		t.Run(proto, func(t *testing.T) {
			hc := ts.Client()
			if proto == "HTTP/1.1" {
				tr := hc.Transport.(*http.Transport).Clone()
				tr.ForceAttemptHTTP2 = false
				tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
				tr.Protocols = new(http.Protocols)
				tr.Protocols.SetHTTP1(true)
				hc = &http.Client{Transport: tr}
			}
			get := func(cookie int) (*http.Response, error) {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+apiv1connect.MetricsServiceGetLatestProcedure, strings.NewReader("{}"))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Cookie", "x="+strings.Repeat("c", cookie))
				return hc.Do(req)
			}
			res, err := get(1 << 10)
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			if res.StatusCode != http.StatusOK || res.Proto != proto {
				t.Fatalf("small header: %s %s", res.Proto, res.Status)
			}
			res, err = get(64 << 10)
			if err == nil {
				_ = res.Body.Close()
				if res.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
					t.Fatalf("oversized header: %s, want 431", res.Status)
				}
				return
			}
			// HTTP/2: the client enforces the advertised
			// SETTINGS_MAX_HEADER_LIST_SIZE itself.
			if proto != "HTTP/2.0" || !strings.Contains(err.Error(), "header list") {
				t.Fatalf("oversized header: %v", err)
			}
		})
	}
}

// TestPublicServerIdleTimeout checks that an idle keep-alive connection is
// closed after http.idle_timeout, and kept before.
func TestPublicServerIdleTimeout(t *testing.T) {
	h := testHTTPLimits()
	ts := startLimitsServer(t, h)
	hc := ts.Client()
	reused := func() bool {
		var r bool
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { r = i.Reused }})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+apiv1connect.MetricsServiceGetLatestProcedure, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("status %s", res.Status)
		}
		return r
	}
	reused()
	if !reused() {
		t.Fatal("connection not reused right away")
	}
	time.Sleep(4 * h.IdleTimeout.Duration)
	if reused() {
		t.Fatal("idle connection still open after idle_timeout")
	}
}
