package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/keystore"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// startLimitedGateway serves a gateway with opts on Listener(l), like the panel does.
func startLimitedGateway(t *testing.T, pool *pgxpool.Pool, ca *pki.CA, opts Options) controlEnv {
	t.Helper()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	opts.Hostnames = []string{"localhost"}
	opts.HeartbeatInterval, opts.MetricsInterval = time.Second, 10*time.Second
	opts.CertValidity, opts.ActionTTL = 90*24*time.Hour, time.Minute
	if opts.HelloTimeout == 0 {
		opts.HelloTimeout = 5 * time.Second
	}
	opts.Audit, opts.Telemetry = audit.New(pool, quiet), telemetry.New()
	g := New(pool, ca, keystore.NewSigner(newKey(t)), quiet, opts)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := g.GRPCServer()
	go func() { _ = srv.Serve(g.Listener(lis)) }()
	t.Cleanup(srv.Stop)
	return controlEnv{g: g, addr: lis.Addr().String(), ca: ca}
}

// dial returns a client connection with the agent's certificate.
func (e controlEnv) dial(t *testing.T, a testAgent) *grpc.ClientConn {
	t.Helper()
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS13, ServerName: "localhost", RootCAs: e.ca.Pool(),
		Certificates: []tls.Certificate{{Certificate: [][]byte{a.cert.Raw}, PrivateKey: a.key, Leaf: a.cert}},
	}
	cc, err := grpc.NewClient(e.addr, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

// hello sends a Hello and waits for the Welcome.
func hello(t *testing.T, stream agentv1.AgentGatewayService_ControlClient, h *agentv1.Hello) {
	t.Helper()
	if err := stream.Send(helloMsg(h)); err != nil {
		t.Fatal(err)
	}
	m, err := stream.Recv()
	if err != nil || m.GetWelcome() == nil {
		t.Fatalf("expected welcome, got %v %v", m, err)
	}
}

// answerPings acknowledges and answers every ping action on stream until it ends.
func answerPings(stream agentv1.AgentGatewayService_ControlClient) {
	for {
		m, err := stream.Recv()
		if err != nil {
			return
		}
		sa := m.GetAction()
		if sa == nil {
			continue
		}
		var env agentv1.ActionEnvelope
		if err := proto.Unmarshal(sa.GetPayload(), &env); err != nil || env.GetPing() == nil {
			continue
		}
		_ = stream.Send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_ActionAck{ActionAck: &agentv1.ActionAck{
			ActionId: env.GetActionId(), Status: agentv1.AckStatus_ACK_STATUS_ACCEPTED,
		}}})
		_ = stream.Send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_ActionResult{ActionResult: &agentv1.ActionResult{
			ActionId: env.GetActionId(), Status: agentv1.ResultStatus_RESULT_STATUS_OK,
			Result: &agentv1.ActionResult_Ping{Ping: &agentv1.PingResult{Payload: env.GetPing().GetPayload()}},
		}}})
	}
}

func ping(ctx context.Context, g *Gateway, id uuid.UUID) error {
	res, err := g.Execute(ctx, Request{AgentID: id, RequestedBy: "test", AuditID: uuid.NewString(), Set: func(e *agentv1.ActionEnvelope) {
		e.Action = &agentv1.ActionEnvelope_Ping{Ping: &agentv1.PingAction{Payload: "p"}}
	}})
	if err != nil {
		return err
	}
	if res.GetPing().GetPayload() != "p" {
		return errors.New("unexpected ping result")
	}
	return nil
}

// TestRegisterWithoutGlobalLock locks the server row of agent A while A
// connects, so that A's registration waits in the database. The registry
// must stay usable for everybody else: IsConnected(B) answers at once, and B
// connects and answers a ping.
func TestRegisterWithoutGlobalLock(t *testing.T) {
	pool := startDB(t)
	q := sqlc.New(pool)
	ca := testCA(t)
	env := startLimitedGateway(t, pool, ca, Options{DBTimeout: 20 * time.Second})
	a := newTestAgent(t, ca, pki.KindNode)
	a.register(t, q, a.id, pki.KindNode)
	b := newTestAgent(t, ca, pki.KindNode)
	b.register(t, q, b.id, pki.KindNode)
	ctx := context.Background()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT 1 FROM servers WHERE id = $1 FOR UPDATE", a.id); err != nil {
		t.Fatal(err)
	}

	streamA, cancelA := env.open(t, a)
	defer cancelA()
	if err := streamA.Send(helloMsg(&agentv1.Hello{AgentVersion: "a"})); err != nil {
		t.Fatal(err)
	}
	// Wait until A's registration blocks on the row lock.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock'").Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("registration of A does not wait for the row lock")
		}
		time.Sleep(10 * time.Millisecond)
	}

	start := time.Now()
	if env.g.IsConnected(b.id) {
		t.Fatal("B connected before it said hello")
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("IsConnected(B) took %s while A's registration waits", d)
	}

	streamB, cancelB := env.open(t, b)
	defer cancelB()
	hello(t, streamB, &agentv1.Hello{AgentVersion: "b"})
	go answerPings(streamB)
	pctx, pcancel := context.WithTimeout(ctx, 5*time.Second)
	defer pcancel()
	if err := ping(pctx, env.g, b.id); err != nil {
		t.Fatalf("ping B while A waits: %v", err)
	}
	if env.g.IsConnected(a.id) {
		t.Fatal("A registered while its row is locked")
	}

	// Releasing the lock lets A finish.
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	m, err := streamA.Recv()
	if err != nil || m.GetWelcome() == nil {
		t.Fatalf("A: expected welcome after the lock was released, got %v %v", m, err)
	}
	if !env.g.IsConnected(a.id) || serverStatus(t, q, a.id) != "online" {
		t.Fatal("A not online after the lock was released")
	}
}

// TestRegisterDBTimeout checks that a registration whose database write does
// not finish within agent.db_timeout is refused with Unavailable (the agent
// retries) and counted in zenitdeck_agent_db_errors_total{op="online"}.
func TestRegisterDBTimeout(t *testing.T) {
	pool := startDB(t)
	q := sqlc.New(pool)
	ca := testCA(t)
	env := startLimitedGateway(t, pool, ca, Options{DBTimeout: 300 * time.Millisecond})
	a := newTestAgent(t, ca, pki.KindNode)
	a.register(t, q, a.id, pki.KindNode)
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT 1 FROM servers WHERE id = $1 FOR UPDATE", a.id); err != nil {
		t.Fatal(err)
	}
	stream, cancel := env.open(t, a)
	defer cancel()
	if err := stream.Send(helloMsg(&agentv1.Hello{})); err != nil {
		t.Fatal(err)
	}
	st, _ := recvUntilError(stream)
	if st.Code() != codes.Unavailable {
		t.Fatalf("code %v (%s), want Unavailable", st.Code(), st.Message())
	}
	if got := testutil.ToFloat64(env.g.tm.AgentDBErrors.WithLabelValues(telemetry.DBOpOnline)); got != 1 {
		t.Fatalf("agent_db_errors_total{op=online} = %v", got)
	}
	if env.g.IsConnected(a.id) {
		t.Fatal("agent registered although its database write failed")
	}
}

// TestHandshakeTimeout opens a TCP connection that never starts TLS: the
// gateway closes it after agent.handshake_timeout.
func TestHandshakeTimeout(t *testing.T) {
	tests := []struct {
		name    string
		timeout time.Duration
	}{
		{"short", 200 * time.Millisecond},
		{"longer", 600 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := startLimitedGateway(t, nil, testCA(t), Options{HandshakeTimeout: tt.timeout})
			c, err := net.Dial("tcp", env.addr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			start := time.Now()
			_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
			_, err = c.Read(make([]byte, 1))
			elapsed := time.Since(start)
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				t.Fatalf("connection still open after %s", elapsed)
			}
			if elapsed < tt.timeout/2 || elapsed > tt.timeout+3*time.Second {
				t.Fatalf("connection closed after %s, want about %s", elapsed, tt.timeout)
			}
		})
	}
}

// TestMaxConnections checks that connections beyond agent.max_connections
// wait in the listener (they are not served) until one is closed.
func TestMaxConnections(t *testing.T) {
	env := startLimitedGateway(t, nil, testCA(t), Options{MaxConnections: 1, HandshakeTimeout: 300 * time.Millisecond})
	first, err := net.Dial("tcp", env.addr)
	if err != nil {
		t.Fatal(err)
	}
	waitGauge := func(want float64) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for testutil.ToFloat64(env.g.tm.AgentConnectionsOpen) != want {
			if time.Now().After(deadline) {
				t.Fatalf("agent_tcp_connections = %v, want %v", testutil.ToFloat64(env.g.tm.AgentConnectionsOpen), want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitGauge(1)
	// The first connection is closed by the handshake timeout; only then is
	// the second one accepted (and closed after its own timeout).
	second, err := net.Dial("tcp", env.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Close() }()
	_ = first.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := first.Read(make([]byte, 1)); err == nil {
		t.Fatal("first connection not closed")
	}
	_ = first.Close()
	_ = second.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := second.Read(make([]byte, 1)); err == nil {
		t.Fatal("second connection not closed")
	}
	waitGauge(0)
}

// TestMaxStreamsPerConnection opens a second Control stream on a connection
// limited to one stream: it does not get through, the first stays connected.
func TestMaxStreamsPerConnection(t *testing.T) {
	pool := startDB(t)
	q := sqlc.New(pool)
	ca := testCA(t)
	tests := []struct {
		name string
		opts Options
	}{
		{"transport limit", Options{MaxStreamsPerConnection: 1}},
		// Cluster agent tunnels raise the transport limit; node agent
		// streams are still bounded per connection.
		{"per connection count", Options{MaxStreamsPerConnection: 1, TransportMaxStreams: 8}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := startLimitedGateway(t, pool, ca, tt.opts)
			a := newTestAgent(t, ca, pki.KindNode)
			a.register(t, q, a.id, pki.KindNode)
			cc := env.dial(t, a)
			client := agentv1.NewAgentGatewayServiceClient(cc)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			first, err := client.Control(ctx)
			if err != nil {
				t.Fatal(err)
			}
			hello(t, first, &agentv1.Hello{})
			go answerPings(first)

			sctx, scancel := context.WithTimeout(ctx, time.Second)
			defer scancel()
			second, err := client.Control(sctx)
			if err == nil {
				err = second.Send(helloMsg(&agentv1.Hello{}))
				// Send reports io.EOF once the server ended the stream;
				// the refusal status is only available from Recv.
				if err == nil || errors.Is(err, io.EOF) {
					_, err = second.Recv()
				}
			}
			if code := status.Code(err); code != codes.DeadlineExceeded && code != codes.Unavailable && code != codes.ResourceExhausted {
				t.Fatalf("second stream: %v, want it refused", err)
			}
			if got := testutil.ToFloat64(env.g.tm.AgentConnections.WithLabelValues("accepted")); got != 1 {
				t.Fatalf("connections_total{accepted} = %v, want 1", got)
			}
			pctx, pcancel := context.WithTimeout(ctx, 5*time.Second)
			defer pcancel()
			if err := ping(pctx, env.g, a.id); err != nil {
				t.Fatalf("first stream no longer usable: %v", err)
			}
		})
	}
}

// TestHelloAgentVersion connects agents whose version strings are too long
// or not valid UTF-8: they connect, the stored version is cleaned and cut.
func TestHelloAgentVersion(t *testing.T) {
	pool := startDB(t)
	q := sqlc.New(pool)
	ca := testCA(t)
	env := startLimitedGateway(t, pool, ca, Options{})
	tests := []struct {
		name    string
		version string
		want    string
	}{
		{"70 multibyte characters", strings.Repeat("ä", 70), strings.Repeat("ä", maxAgentVersionLen/2)},
		{"NUL", "1.0\x00.0", "1.0.0"},
		{"plain", "1.2.3", "1.2.3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTestAgent(t, ca, pki.KindNode)
			a.register(t, q, a.id, pki.KindNode)
			stream, cancel := env.open(t, a)
			defer cancel()
			hello(t, stream, &agentv1.Hello{AgentVersion: tt.version})
			s, err := q.GetServer(context.Background(), a.id)
			if err != nil {
				t.Fatal(err)
			}
			if s.AgentVersion != tt.want || !utf8.ValidString(s.AgentVersion) || len(s.AgentVersion) > maxAgentVersionLen {
				t.Fatalf("stored version %q, want %q", s.AgentVersion, tt.want)
			}
		})
	}
}

// TestAgentEventsStored sends more events than the per-connection budget:
// only events within the budget are stored, and only the newest
// agent.events_keep of them are kept.
func TestAgentEventsStored(t *testing.T) {
	pool := startDB(t)
	q := sqlc.New(pool)
	ca := testCA(t)
	tests := []struct {
		name       string
		keep       int
		budget     int
		send       int
		wantStored []string
		wantDrops  float64
	}{
		{"cap", 3, 10, 6, []string{"e5", "e4", "e3"}, 0},
		{"budget", 10, 4, 7, []string{"e3", "e2", "e1", "e0"}, 3},
		{"cap and budget", 2, 4, 7, []string{"e3", "e2"}, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := startLimitedGateway(t, pool, ca, Options{EventsKeep: tt.keep, EventLogPerMinute: tt.budget})
			a := newTestAgent(t, ca, pki.KindNode)
			a.register(t, q, a.id, pki.KindNode)
			stream, cancel := env.open(t, a)
			defer cancel()
			hello(t, stream, &agentv1.Hello{})
			for i := 0; i < tt.send; i++ {
				ev := &agentv1.Event{Kind: "test\x00kind", Message: "e" + string(rune('0'+i)), Attributes: map[string]string{"unit": "x.service"}}
				if err := stream.Send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_Event{Event: ev}}); err != nil {
					t.Fatal(err)
				}
			}
			// A heartbeat after the events: once it is processed, so are they.
			if err := stream.Send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_Inventory{Inventory: &agentv1.Inventory{Hostname: "done"}}}); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				s, err := q.GetServer(context.Background(), a.id)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(s.Inventory), "done") {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("messages not processed")
				}
				time.Sleep(10 * time.Millisecond)
			}
			rows, err := q.ListAgentEvents(context.Background(), sqlc.ListAgentEventsParams{ServerID: a.id, Limit: 100})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, r := range rows {
				if r.Kind != "testkind" {
					t.Fatalf("kind %q not cleaned", r.Kind)
				}
				got = append(got, r.Message)
			}
			if strings.Join(got, ",") != strings.Join(tt.wantStored, ",") {
				t.Fatalf("stored %v, want %v", got, tt.wantStored)
			}
			if d := testutil.ToFloat64(env.g.tm.AgentMessagesDropped.WithLabelValues(telemetry.DropEvent)); d != tt.wantDrops {
				t.Fatalf("messages_dropped_total{kind=event} = %v, want %v", d, tt.wantDrops)
			}
		})
	}
}
