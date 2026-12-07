package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/keystore"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/metrics"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"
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
				if got := c.enqueue(context.Background(), &agentv1.PanelMessage{}); got != tt.wantEnqueue {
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
		{"oversized inventory is shortened", &agentv1.Hello{Inventory: &agentv1.Inventory{Hostname: big}}, ""},
		{"2000 interfaces are shortened", &agentv1.Hello{Inventory: &agentv1.Inventory{Interfaces: manyInterfaces(2000)}}, ""},
		{"too many file roots", &agentv1.Hello{Capabilities: &agentv1.Capabilities{FileRoots: make([]string, MaxFileRoots+1)}}, "too many file roots"},
		{"file root too long", &agentv1.Hello{Capabilities: &agentv1.Capabilities{FileRoots: []string{"/" + strings.Repeat("a", MaxFileRootLen)}}}, "too long"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv, caps, err := helloJSON(tt.hello)
			if tt.wantErr == "" {
				if err != nil || inv.JSON == nil || caps == nil {
					t.Fatalf("helloJSON = %s, %s, %v", inv.JSON, caps, err)
				}
				if len(inv.JSON) > MaxInventoryBytes {
					t.Fatalf("inventory JSON %d bytes", len(inv.JSON))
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
		{errCertExpired, telemetry.DisconnectCertExpired},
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

// manyInterfaces returns n virtual interfaces with two addresses each.
func manyInterfaces(n int) []*agentv1.NetworkInterface {
	out := make([]*agentv1.NetworkInterface, n)
	for i := range n {
		out[i] = &agentv1.NetworkInterface{
			Name: fmt.Sprintf("veth%06d", i), Mac: "02:42:ac:11:00:02",
			Addresses: []string{fmt.Sprintf("fe80::42:acff:fe11:%x/64", i), fmt.Sprintf("10.%d.%d.1/24", i/256, i%256)},
		}
	}
	return out
}

// TestInventoryMessageShortened checks that an oversized Inventory message is
// shortened with a throttled warning instead of being dropped.
func TestInventoryShortenedWarning(t *testing.T) {
	g := newTestGateway(nil)
	rec := &recorder{}
	for range inventoryWarnsPerMinute + 5 {
		inv, _, err := helloJSON(&agentv1.Hello{Inventory: &agentv1.Inventory{Interfaces: manyInterfaces(2000)}})
		if err != nil {
			t.Fatal(err)
		}
		g.warnInventoryShortened(slog.New(rec), "hello", inv)
	}
	logs := rec.find("agent inventory too large, shortened")
	if len(logs) != inventoryWarnsPerMinute || logs[0]["dropped_interfaces"].(int64) <= 0 {
		t.Fatalf("%d warnings: %v", len(logs), logs)
	}
}

// TestExecuteFullSendQueue checks that Execute honors its context while the
// send queue of a slow agent stays full: it returns within the deadline with
// the context error, counts the action as canceled and leaves nothing pending.
func TestExecuteFullSendQueue(t *testing.T) {
	tests := []struct {
		name    string
		ctx     func() (context.Context, context.CancelFunc)
		wantErr error
	}{
		{"deadline", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 50*time.Millisecond)
		}, context.DeadlineExceeded},
		{"canceled", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(20*time.Millisecond, cancel)
			return ctx, cancel
		}, context.Canceled},
		{"already canceled", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, cancel
		}, context.Canceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := New(nil, nil, keystore.NewSigner(newKey(t)), slog.New(slog.NewTextHandler(io.Discard, nil)), Options{
				Telemetry: telemetry.New(), ActionTTL: time.Minute,
			})
			id := uuid.New()
			c, cancelConn := g.testConn(id, nil)
			defer cancelConn(nil)
			for len(c.send) < cap(c.send) {
				c.send <- &agentv1.PanelMessage{}
			}
			g.conns[id] = c
			ctx, cancel := tt.ctx()
			defer cancel()
			start := time.Now()
			_, err := g.Execute(ctx, Request{AgentID: id, Set: func(e *agentv1.ActionEnvelope) {
				e.Action = &agentv1.ActionEnvelope_Ping{Ping: &agentv1.PingAction{}}
			}})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Execute: %v, want %v", err, tt.wantErr)
			}
			if d := time.Since(start); d > time.Second {
				t.Fatalf("Execute returned after %s", d)
			}
			c.mu.Lock()
			pending := len(c.pending)
			c.mu.Unlock()
			if pending != 0 {
				t.Fatalf("%d actions left pending", pending)
			}
			if got := testutil.ToFloat64(g.tm.Actions.WithLabelValues("ping", "canceled")); got != 1 {
				t.Fatalf("actions_total{ping,canceled} = %v", got)
			}
			if len(c.send) != cap(c.send) {
				t.Fatalf("queue length changed to %d", len(c.send))
			}
		})
	}
}

// fakeIdentityDB answers the identity queries with fixed results.
type fakeIdentityDB struct {
	cert      sqlc.AgentCert
	certErr   error
	serverErr error
}

func (f fakeIdentityDB) GetAgentCert(context.Context, string) (sqlc.AgentCert, error) {
	return f.cert, f.certErr
}

func (f fakeIdentityDB) GetServer(_ context.Context, id uuid.UUID) (sqlc.Server, error) {
	return sqlc.Server{ID: id}, f.serverErr
}

// testCA returns a fresh internal CA.
func testCA(t *testing.T) *pki.CA {
	t.Helper()
	data, err := pki.Generate()
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.Load(data)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// issueAgentCert signs a node certificate for agentID with the given validity.
func issueAgentCert(t *testing.T, ca *pki.CA, agentID uuid.UUID, key ed25519.PrivateKey, validity time.Duration) *x509.Certificate {
	t.Helper()
	issued, err := ca.SignAgentCSR(csrPEM(t, key), agentID, pki.KindNode, validity)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(mustPEM(t, issued.PEM))
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// TestIdentifyErrors checks the classification of failed identity checks:
// rejected certificates get PermissionDenied (reason certificate), database
// errors Unavailable (reason internal, logged at error level).
func TestIdentifyErrors(t *testing.T) {
	ca := testCA(t)
	agentID := uuid.New()
	cert := issueAgentCert(t, ca, agentID, newKey(t), 24*time.Hour)
	serial := pki.SerialString(cert.SerialNumber)
	revokedAt := time.Now()
	good := sqlc.AgentCert{Serial: serial, AgentID: agentID, AgentKind: pki.KindNode}
	dbDown := errors.New("connection refused")
	tests := []struct {
		name       string
		db         fakeIdentityDB
		wantCode   codes.Code
		wantReason string
		wantLevel  slog.Level
	}{
		{"accepted", fakeIdentityDB{cert: good}, codes.OK, "", 0},
		{"unknown certificate", fakeIdentityDB{certErr: pgx.ErrNoRows}, codes.PermissionDenied, telemetry.RejectCertificate, slog.LevelWarn},
		{"revoked certificate", fakeIdentityDB{cert: sqlc.AgentCert{Serial: serial, AgentID: agentID, AgentKind: pki.KindNode, RevokedAt: &revokedAt}},
			codes.PermissionDenied, telemetry.RejectCertificate, slog.LevelWarn},
		{"record of another agent", fakeIdentityDB{cert: sqlc.AgentCert{Serial: serial, AgentID: uuid.New(), AgentKind: pki.KindNode}},
			codes.PermissionDenied, telemetry.RejectCertificate, slog.LevelWarn},
		{"record of another kind", fakeIdentityDB{cert: sqlc.AgentCert{Serial: serial, AgentID: agentID, AgentKind: pki.KindCluster}},
			codes.PermissionDenied, telemetry.RejectCertificate, slog.LevelWarn},
		{"server deleted", fakeIdentityDB{cert: good, serverErr: pgx.ErrNoRows}, codes.PermissionDenied, telemetry.RejectCertificate, slog.LevelWarn},
		{"database error on certificate", fakeIdentityDB{certErr: dbDown}, codes.Unavailable, telemetry.RejectInternal, slog.LevelError},
		{"database timeout on certificate", fakeIdentityDB{certErr: context.DeadlineExceeded}, codes.Unavailable, telemetry.RejectInternal, slog.LevelError},
		{"database error on server", fakeIdentityDB{cert: good, serverErr: dbDown}, codes.Unavailable, telemetry.RejectInternal, slog.LevelError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newTestGateway(nil)
			rec := &recorder{}
			id, err := checkIdentity(context.Background(), tt.db, cert)
			if tt.wantCode == codes.OK {
				if err != nil || id.agentID != agentID || id.serial != serial {
					t.Fatalf("checkIdentity = %+v, %v", id, err)
				}
				return
			}
			st := status.Convert(g.rejectIdentity(slog.New(rec), err))
			if st.Code() != tt.wantCode {
				t.Fatalf("code %v, want %v (%v)", st.Code(), tt.wantCode, err)
			}
			if got := testutil.ToFloat64(g.tm.AgentConnectionsRejected.WithLabelValues(tt.wantReason)); got != 1 {
				t.Fatalf("rejected{reason=%s} = %v", tt.wantReason, got)
			}
			other := map[string]string{telemetry.RejectCertificate: telemetry.RejectInternal, telemetry.RejectInternal: telemetry.RejectCertificate}[tt.wantReason]
			if got := testutil.ToFloat64(g.tm.AgentConnectionsRejected.WithLabelValues(other)); got != 0 {
				t.Fatalf("rejected{reason=%s} = %v", other, got)
			}
			rec.mu.Lock()
			defer rec.mu.Unlock()
			if len(rec.records) != 1 || rec.records[0].Level != tt.wantLevel {
				t.Fatalf("log records %v, want one at %v", rec.records, tt.wantLevel)
			}
		})
	}
}

// TestLivenessClosesExpiredCertificates checks with an injected clock that a
// connection whose client certificate expired is closed with errCertExpired
// (disconnect reason cert_expired) and a valid one stays open.
func TestLivenessClosesExpiredCertificates(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		notAfter  time.Time
		lastSeen  time.Time
		wantCause error
	}{
		{"valid certificate", now.Add(time.Hour), now, nil},
		{"expires exactly now", now, now, nil},
		{"expired a second ago", now.Add(-time.Second), now, errCertExpired},
		{"expired long ago", now.Add(-30 * 24 * time.Hour), now, errCertExpired},
		{"valid but heartbeats missed", now.Add(time.Hour), now.Add(-time.Hour), errHeartbeatTimeout},
		{"expired and heartbeats missed", now.Add(-time.Second), now.Add(-time.Hour), errCertExpired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newTestGateway(nil)
			g.now = func() time.Time { return now }
			cert := &x509.Certificate{NotBefore: now.Add(-90 * 24 * time.Hour), NotAfter: tt.notAfter}
			id := uuid.New()
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			c := g.newConn(id, "01", cert, &agentv1.Hello{}, cancel, ctx.Done())
			c.seen = tt.lastSeen
			g.conns[id] = c
			g.checkLiveness(now)
			cause := context.Cause(ctx)
			if tt.wantCause == nil {
				if cause != nil {
					t.Fatalf("connection closed: %v", cause)
				}
				return
			}
			if !errors.Is(cause, tt.wantCause) {
				t.Fatalf("cause %v, want %v", cause, tt.wantCause)
			}
			if errors.Is(tt.wantCause, errCertExpired) && disconnectReason(cause) != telemetry.DisconnectCertExpired {
				t.Fatalf("reason %q", disconnectReason(cause))
			}
		})
	}
}
