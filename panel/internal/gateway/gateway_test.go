package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/metrics"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func newTestConn() (*conn, context.CancelCauseFunc) {
	return newTestGateway(nil).testConn(uuid.New(), nil)
}

// newTestGateway returns a gateway without database (handlers that do not
// store anything) and with its own telemetry.
func newTestGateway(ing MetricsIngester) *Gateway {
	return New(nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), Options{
		Metrics: ing, Telemetry: telemetry.New(), HeartbeatInterval: time.Second,
	})
}

// testConn creates a registry entry like Control does.
func (g *Gateway) testConn(id uuid.UUID, cert *x509.Certificate) (*conn, context.CancelCauseFunc) {
	ctx, cancel := context.WithCancelCause(context.Background())
	c := g.newConn(id, "01", cert, &agentv1.Hello{}, cancel, ctx.Done())
	c.send = make(chan *agentv1.PanelMessage, 4)
	return c, cancel
}

// TestConnTeardown covers an action racing with the teardown of its conn: it
// must fail at once with ErrDisconnected instead of waiting for its timeout.
func TestConnTeardown(t *testing.T) {
	tests := []struct {
		name         string
		teardown     func(c *conn, cancel context.CancelCauseFunc)
		wantRegister bool
		wantEnqueue  bool
	}{
		{"open conn", func(*conn, context.CancelCauseFunc) {}, true, true},
		{"failPending ran before register", func(c *conn, cancel context.CancelCauseFunc) {
			cancel(errors.New("gone"))
			c.failPending(ErrDisconnected)
		}, false, false},
		{"closed but not yet cleaned up", func(_ *conn, cancel context.CancelCauseFunc) { cancel(errors.New("gone")) }, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The enqueue result must not depend on select's random choice.
			for range 200 {
				c, cancel := newTestConn()
				tt.teardown(c, cancel)
				ch, ok := c.register("a1")
				if ok != tt.wantRegister {
					t.Fatalf("register ok = %v, want %v", ok, tt.wantRegister)
				}
				if got := c.enqueue(&agentv1.PanelMessage{}); got != tt.wantEnqueue {
					t.Fatalf("enqueue = %v, want %v", got, tt.wantEnqueue)
				}
				if ok {
					c.failPending(ErrDisconnected)
					if o := <-ch; !errors.Is(o.err, ErrDisconnected) {
						t.Fatalf("pending outcome %v", o.err)
					}
				}
				cancel(nil)
			}
		})
	}
}

func TestHelloJSON(t *testing.T) {
	big := strings.Repeat("x", MaxInventoryBytes)
	tests := []struct {
		name    string
		hello   *agentv1.Hello
		wantErr string
	}{
		{"empty hello", &agentv1.Hello{}, ""},
		{"normal hello", &agentv1.Hello{
			Inventory:    &agentv1.Inventory{Hostname: "web01", OsId: "debian"},
			Capabilities: &agentv1.Capabilities{Terminal: true, FileRoots: []string{"/etc", "/srv"}},
		}, ""},
		{"oversized inventory", &agentv1.Hello{Inventory: &agentv1.Inventory{Hostname: big}}, "too large"},
		{"too many file roots", &agentv1.Hello{Capabilities: &agentv1.Capabilities{FileRoots: make([]string, MaxFileRoots+1)}}, "too many file roots"},
		{"file root too long", &agentv1.Hello{Capabilities: &agentv1.Capabilities{FileRoots: []string{"/" + strings.Repeat("a", MaxFileRootLen)}}}, "too long"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv, caps, err := helloJSON(tt.hello)
			if tt.wantErr == "" {
				if err != nil || inv == nil || caps == nil {
					t.Fatalf("helloJSON = %s, %s, %v", inv, caps, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

// recorder collects log records.
type recorder struct {
	mu      sync.Mutex
	records []slog.Record
}

func (r *recorder) Enabled(context.Context, slog.Level) bool { return true }
func (r *recorder) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	r.records = append(r.records, rec)
	r.mu.Unlock()
	return nil
}
func (r *recorder) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *recorder) WithGroup(string) slog.Handler      { return r }

func (r *recorder) find(msg string) []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []map[string]any
	for _, rec := range r.records {
		if rec.Message != msg {
			continue
		}
		m := map[string]any{"level": rec.Level}
		rec.Attrs(func(a slog.Attr) bool { m[a.Key] = a.Value.Any(); return true })
		out = append(out, m)
	}
	return out
}

func newKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func csrPEM(t *testing.T, key ed25519.PrivateKey) []byte {
	t.Helper()
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}

func parseCSR(t *testing.T, key ed25519.PrivateKey) *x509.CertificateRequest {
	t.Helper()
	block, _ := pem.Decode(csrPEM(t, key))
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return csr
}

// TestRenewalDecision covers the renewal policy: key continuity, renewal
// point (2/3 of the lifetime minus slack) and minimum interval.
func TestRenewalDecision(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	key, other := newKey(t), newKey(t)
	// A 90 day certificate; 2/3 is reached after 60 days.
	certAt := func(age time.Duration) *x509.Certificate {
		nb := now.Add(-age)
		return &x509.Certificate{NotBefore: nb, NotAfter: nb.Add(90 * 24 * time.Hour), PublicKey: key.Public()}
	}
	g := New(nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), Options{
		RenewalFraction: 2.0 / 3.0, RenewalSlack: time.Hour, RenewalMinInterval: time.Hour,
	})
	tests := []struct {
		name       string
		cert       *x509.Certificate
		csrKey     ed25519.PrivateKey
		lastIssued time.Time
		want       string
	}{
		{"due", certAt(61 * 24 * time.Hour), key, now.Add(-61 * 24 * time.Hour), telemetry.RenewalIssued},
		{"within slack before the renewal point", certAt(60*24*time.Hour - 30*time.Minute), key, time.Time{}, telemetry.RenewalIssued},
		{"too early", certAt(59 * 24 * time.Hour), key, time.Time{}, telemetry.RenewalNotDue},
		{"fresh certificate", certAt(time.Minute), key, now.Add(-time.Minute), telemetry.RenewalNotDue},
		{"different key", certAt(61 * 24 * time.Hour), other, time.Time{}, telemetry.RenewalKeyMismatch},
		{"different key of a fresh certificate", certAt(time.Minute), other, time.Time{}, telemetry.RenewalKeyMismatch},
		{"too frequent", certAt(61 * 24 * time.Hour), key, now.Add(-30 * time.Minute), telemetry.RenewalTooFrequent},
		{"interval just passed", certAt(61 * 24 * time.Hour), key, now.Add(-time.Hour), telemetry.RenewalIssued},
		{"no certificate on the connection", nil, key, time.Time{}, telemetry.RenewalError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := g.renewalDecision(now, tt.cert, parseCSR(t, tt.csrKey), tt.lastIssued)
			if got != tt.want || (err == nil) != (tt.want == telemetry.RenewalIssued) {
				t.Fatalf("renewalDecision = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

// fakeIngester returns a fixed outcome or panics.
type fakeIngester struct {
	res   metrics.Result
	err   error
	panic bool
}

func (f fakeIngester) Ingest(context.Context, uuid.UUID, *agentv1.MetricsBatch) (metrics.Result, error) {
	if f.panic {
		panic("ingester panic (test)")
	}
	return f.res, f.err
}

func metricsMsg(n int) *agentv1.AgentMessage {
	b := &agentv1.MetricsBatch{}
	for range n {
		b.Samples = append(b.Samples, &agentv1.MetricSample{})
	}
	return &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_Metrics{Metrics: b}}
}

// TestIngestTelemetry checks the counters of every ingest outcome.
func TestIngestTelemetry(t *testing.T) {
	tests := []struct {
		name            string
		ing             fakeIngester
		wantBatch       string
		wantRejectedBy  string
		wantAccepted    float64
		wantRejected    float64
		wantWarnRecords int
	}{
		{"accepted", fakeIngester{res: metrics.Result{Accepted: 3}}, telemetry.BatchAccepted, "", 3, 0, 0},
		{"accepted with rejected samples", fakeIngester{res: metrics.Result{Accepted: 2, Rejected: 1}}, telemetry.BatchAccepted, "", 2, 1, 0},
		{"rate limited", fakeIngester{res: metrics.Result{Rejected: 3}, err: metrics.ErrRateLimited}, telemetry.BatchRateLimited, telemetry.BatchRateLimited, 0, 3, 1},
		{"too large", fakeIngester{err: metrics.ErrBatchTooLarge}, telemetry.BatchTooLarge, telemetry.BatchTooLarge, 0, 3, 1},
		{"database error", fakeIngester{err: errors.New("db down")}, telemetry.BatchError, telemetry.BatchDBError, 0, 3, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newTestGateway(tt.ing)
			rec := &recorder{}
			c, cancel := g.testConn(uuid.New(), nil)
			defer cancel(nil)
			// Three identical batches: counters add up, warnings are throttled.
			for range 3 {
				if !g.safeHandle(context.Background(), slog.New(rec), c, metricsMsg(3)) {
					t.Fatal("handler failed")
				}
			}
			tm := g.tm
			if got := testutil.ToFloat64(tm.MetricsBatches.WithLabelValues(tt.wantBatch)); got != 3 {
				t.Errorf("batches{result=%s} = %v, want 3", tt.wantBatch, got)
			}
			if tt.wantRejectedBy != "" {
				if got := testutil.ToFloat64(tm.MetricsBatchesRejected.WithLabelValues(tt.wantRejectedBy)); got != 3 {
					t.Errorf("batches_rejected{reason=%s} = %v, want 3", tt.wantRejectedBy, got)
				}
			}
			if got := testutil.ToFloat64(tm.MetricsSamples.WithLabelValues("accepted")); got != 3*tt.wantAccepted {
				t.Errorf("samples{accepted} = %v, want %v", got, 3*tt.wantAccepted)
			}
			if got := testutil.ToFloat64(tm.MetricsSamples.WithLabelValues("rejected")); got != 3*tt.wantRejected {
				t.Errorf("samples{rejected} = %v, want %v", got, 3*tt.wantRejected)
			}
			if got := testutil.CollectAndCount(tm.IngestDuration); got != 1 {
				t.Errorf("ingest duration histogram missing")
			}
			if got := len(rec.find("metrics batch rejected")); got != tt.wantWarnRecords {
				t.Errorf("%d warnings, want %d", got, tt.wantWarnRecords)
			}
		})
	}
}

// TestSafeHandlePanic checks that a panic while handling one agent's message
// closes only that agent's stream.
func TestSafeHandlePanic(t *testing.T) {
	g := newTestGateway(fakeIngester{panic: true})
	rec := &recorder{}
	bad, cancelBad := g.testConn(uuid.New(), nil)
	defer cancelBad(nil)
	good, cancelGood := g.testConn(uuid.New(), nil)
	defer cancelGood(nil)
	if g.safeHandle(context.Background(), slog.New(rec), bad, metricsMsg(1)) {
		t.Fatal("panic not reported")
	}
	select {
	case <-bad.done:
	default:
		t.Fatal("stream of the panicking agent still open")
	}
	select {
	case <-good.done:
		t.Fatal("other agent's stream closed")
	default:
	}
	logs := rec.find("panic while handling agent message, closing the stream")
	if len(logs) != 1 || logs[0]["level"] != slog.LevelError || !strings.Contains(logs[0]["stack"].(string), "gateway") {
		t.Fatalf("panic record %v", logs)
	}
	// The other agent is still served.
	if !g.safeHandle(context.Background(), slog.New(rec), good, &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_Event{Event: &agentv1.Event{Kind: "x"}}}) {
		t.Fatal("handling another agent's message failed")
	}
}

// TestEventLogThrottle checks the per-connection event budget with an
// injected clock.
func TestEventLogThrottle(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	event := &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_Event{Event: &agentv1.Event{Kind: "service_failed", Message: "x"}}}
	tests := []struct {
		name          string
		budget        int
		events        []time.Duration
		disconnect    bool
		wantEvents    int
		wantSummaries []int64
	}{
		{"inside the budget", 3, []time.Duration{0, time.Second, 2 * time.Second}, false, 3, nil},
		{"excess events are suppressed", 2, []time.Duration{0, 1, 2, 3, 4}, false, 2, nil},
		{"summary at the next event after the window", 2, []time.Duration{0, 1, 2, 3, 4, time.Minute}, false, 3, []int64{3}},
		{"summary at disconnect", 1, []time.Duration{0, 1, 2}, true, 1, []int64{2}},
		{"two windows", 1, []time.Duration{0, 1, time.Minute, time.Minute + 1, time.Minute + 2, 2 * time.Minute}, false, 3, []int64{1, 2}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := New(nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), Options{EventLogPerMinute: tt.budget})
			rec := &recorder{}
			log := slog.New(rec)
			c, cancel := g.testConn(uuid.New(), nil)
			defer cancel(nil)
			for _, off := range tt.events {
				now := t0.Add(off)
				g.now = func() time.Time { return now }
				g.safeHandle(context.Background(), log, c, event)
			}
			if tt.disconnect {
				g.flushEventSummary(log, c, true)
			}
			if got := len(rec.find("agent event")); got != tt.wantEvents {
				t.Errorf("%d event records, want %d", got, tt.wantEvents)
			}
			sums := rec.find("agent events suppressed")
			if len(sums) != len(tt.wantSummaries) {
				t.Fatalf("%d summaries, want %d: %v", len(sums), len(tt.wantSummaries), sums)
			}
			for i, want := range tt.wantSummaries {
				if sums[i]["count"] != want {
					t.Errorf("summary %d count %v, want %d", i, sums[i]["count"], want)
				}
			}
		})
	}
}

// TestUnknownActionLogged checks that acks and results for actions that are
// not pending are logged at info level instead of being dropped silently.
func TestUnknownActionLogged(t *testing.T) {
	tests := []struct {
		name    string
		msg     *agentv1.AgentMessage
		pending bool
		wantLog string
	}{
		{"result for unknown action", &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_ActionResult{ActionResult: &agentv1.ActionResult{ActionId: "a1"}}},
			false, "action result for unknown action"},
		{"ack for unknown action", &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_ActionAck{ActionAck: &agentv1.ActionAck{ActionId: "a1", Status: agentv1.AckStatus_ACK_STATUS_ACCEPTED}}},
			false, "action ack for unknown action"},
		{"result for pending action", &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_ActionResult{ActionResult: &agentv1.ActionResult{ActionId: "a1"}}},
			true, ""},
		{"ack for pending action", &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_ActionAck{ActionAck: &agentv1.ActionAck{ActionId: "a1", Status: agentv1.AckStatus_ACK_STATUS_ACCEPTED}}},
			true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newTestGateway(nil)
			rec := &recorder{}
			id := uuid.New()
			c, cancel := g.testConn(id, nil)
			defer cancel(nil)
			if tt.pending {
				if _, ok := c.register("a1"); !ok {
					t.Fatal("register")
				}
			}
			g.safeHandle(context.Background(), slog.New(rec).With("agent_id", id), c, tt.msg)
			for _, m := range []string{"action result for unknown action", "action ack for unknown action"} {
				logs := rec.find(m)
				if m != tt.wantLog {
					if len(logs) != 0 {
						t.Fatalf("unexpected %q", m)
					}
					continue
				}
				if len(logs) != 1 || logs[0]["level"] != slog.LevelInfo || logs[0]["action_id"] != "a1" {
					t.Fatalf("records %v", logs)
				}
			}
		})
	}
}

func TestDisconnectReason(t *testing.T) {
	tests := []struct {
		cause error
		want  string
	}{
		{errHeartbeatTimeout, telemetry.DisconnectHeartbeatTimeout},
		{errReplaced, telemetry.DisconnectReplaced},
		{errShutdown, telemetry.DisconnectShutdown},
		{errPanic, telemetry.DisconnectPanic},
		{errors.Join(errRevoked, errors.New("server deleted")), telemetry.DisconnectRevoked},
		{io.EOF, telemetry.DisconnectStreamClosed},
		{context.Canceled, telemetry.DisconnectStreamClosed},
	}
	for _, tt := range tests {
		if got := disconnectReason(tt.cause); got != tt.want {
			t.Errorf("disconnectReason(%v) = %q, want %q", tt.cause, got, tt.want)
		}
	}
}

func TestActionTelemetryLabels(t *testing.T) {
	tests := []struct {
		name string
		res  *agentv1.ActionResult
		err  error
		want string
	}{
		{"ok", &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK}, nil, "ok"},
		{"not connected", nil, ErrNotConnected, "not_connected"},
		{"rejected", nil, errors.Join(ErrRejected, errors.New("bad signature")), "rejected"},
		{"disconnected", nil, ErrDisconnected, "disconnected"},
		{"timeout", nil, context.DeadlineExceeded, "canceled"},
		{"other", nil, errors.New("x"), "error"},
	}
	for _, tt := range tests {
		if got := actionResult(tt.res, tt.err); got != tt.want {
			t.Errorf("%s: actionResult = %q, want %q", tt.name, got, tt.want)
		}
	}
	env := &agentv1.ActionEnvelope{Action: &agentv1.ActionEnvelope_Ping{Ping: &agentv1.PingAction{}}}
	if got := actionKind(env); got != "ping" {
		t.Errorf("actionKind = %q", got)
	}
	if got := actionKind(&agentv1.ActionEnvelope{}); got != "unknown" {
		t.Errorf("actionKind of empty envelope = %q", got)
	}
	// Execute against a disconnected agent is counted.
	g := newTestGateway(nil)
	if _, err := g.Execute(context.Background(), Request{AgentID: uuid.New()}); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("Execute: %v", err)
	}
	if got := testutil.ToFloat64(g.tm.Actions.WithLabelValues("unknown", "not_connected")); got != 1 {
		t.Fatalf("actions_total = %v", got)
	}
}
