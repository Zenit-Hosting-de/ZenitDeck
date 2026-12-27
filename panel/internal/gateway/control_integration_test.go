package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/keystore"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// controlEnv is a gateway served on a real mTLS gRPC listener.
type controlEnv struct {
	g    *Gateway
	addr string
	ca   *pki.CA
}

func startGateway(t *testing.T, pool *pgxpool.Pool, ca *pki.CA, setup func(g *Gateway)) controlEnv {
	t.Helper()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	g := New(pool, ca, keystore.NewSigner(newKey(t)), quiet, Options{
		Hostnames: []string{"localhost"}, HeartbeatInterval: time.Second, MetricsInterval: 10 * time.Second,
		CertValidity: 90 * 24 * time.Hour, ActionTTL: time.Minute, HelloTimeout: 300 * time.Millisecond,
		Audit: audit.New(pool, quiet), Telemetry: telemetry.New(),
	})
	if setup != nil {
		setup(g)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := g.GRPCServer()
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return controlEnv{g: g, addr: lis.Addr().String(), ca: ca}
}

// testAgent is an agent identity with a certificate from the CA.
type testAgent struct {
	id     uuid.UUID
	key    ed25519.PrivateKey
	cert   *x509.Certificate
	serial string
}

func newTestAgent(t *testing.T, ca *pki.CA, kind string) testAgent {
	t.Helper()
	a := testAgent{id: uuid.New(), key: newKey(t)}
	issued, err := ca.SignAgentCSR(csrPEM(t, a.key), a.id, kind, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if a.cert, err = x509.ParseCertificate(mustPEM(t, issued.PEM)); err != nil {
		t.Fatal(err)
	}
	a.serial = issued.Serial
	return a
}

// register stores the server row and the certificate record of the agent.
func (a testAgent) register(t *testing.T, q *sqlc.Queries, recordAgent uuid.UUID, kind string) {
	t.Helper()
	ctx := context.Background()
	if _, err := q.CreateServer(ctx, sqlc.CreateServerParams{ID: a.id, Name: "srv-" + a.id.String()[:8], Inventory: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	if err := q.InsertAgentCert(ctx, sqlc.InsertAgentCertParams{Serial: a.serial, AgentID: recordAgent, AgentKind: kind, NotAfter: a.cert.NotAfter}); err != nil {
		t.Fatal(err)
	}
}

// open dials the gateway with the agent's certificate and opens Control.
func (e controlEnv) open(t *testing.T, a testAgent) (agentv1.AgentGatewayService_ControlClient, context.CancelFunc) {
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
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	stream, err := agentv1.NewAgentGatewayServiceClient(cc).Control(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	return stream, cancel
}

func helloMsg(h *agentv1.Hello) *agentv1.AgentMessage {
	return &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_Hello{Hello: h}}
}

// recvUntilError reads until the stream fails and returns the status.
func recvUntilError(stream agentv1.AgentGatewayService_ControlClient) (*status.Status, []*agentv1.PanelMessage) {
	var msgs []*agentv1.PanelMessage
	for {
		m, err := stream.Recv()
		if err != nil {
			return status.Convert(err), msgs
		}
		msgs = append(msgs, m)
	}
}

func serverStatus(t *testing.T, q *sqlc.Queries, id uuid.UUID) string {
	t.Helper()
	s, err := q.GetServer(context.Background(), id)
	if err != nil {
		return "deleted"
	}
	return s.Status
}

func waitCounter(t *testing.T, what string, get func() float64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for get() < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("%s not incremented", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestControlAdmission runs Control over a real mTLS listener for every
// admission path and checks the status code returned to the agent, the
// rejection or disconnect metric and the server status afterwards.
func TestControlAdmission(t *testing.T) {
	pool := startDB(t)
	q := sqlc.New(pool)
	ca := testCA(t)

	tests := []struct {
		name string
		// prepare registers the agent in the database (or not) and returns it.
		prepare func(t *testing.T) testAgent
		// setup changes the gateway before it serves (hooks, shutdown).
		setup func(g *Gateway)
		// talk sends the agent's side of the stream.
		talk       func(t *testing.T, stream agentv1.AgentGatewayService_ControlClient)
		wantCode   codes.Code
		wantReject string // zenitdeck_agent_connections_rejected_total{reason}
		wantStatus string // servers.status afterwards
	}{
		{
			name: "unknown certificate serial",
			prepare: func(t *testing.T) testAgent {
				// Server row, but no agent_certs record for the certificate.
				a := newTestAgent(t, ca, pki.KindNode)
				if _, err := q.CreateServer(context.Background(), sqlc.CreateServerParams{ID: a.id, Name: "srv-" + a.id.String()[:8], Inventory: []byte("{}")}); err != nil {
					t.Fatal(err)
				}
				return a
			},
			talk: func(t *testing.T, s agentv1.AgentGatewayService_ControlClient) {
				_ = s.Send(helloMsg(&agentv1.Hello{}))
			},
			wantCode: codes.PermissionDenied, wantReject: telemetry.RejectCertificate, wantStatus: "offline",
		},
		{
			name: "record belongs to another agent",
			prepare: func(t *testing.T) testAgent {
				a := newTestAgent(t, ca, pki.KindNode)
				a.register(t, q, uuid.New(), pki.KindNode)
				return a
			},
			talk: func(t *testing.T, s agentv1.AgentGatewayService_ControlClient) {
				_ = s.Send(helloMsg(&agentv1.Hello{}))
			},
			wantCode: codes.PermissionDenied, wantReject: telemetry.RejectCertificate, wantStatus: "offline",
		},
		{
			name: "server deleted between identify and registration",
			prepare: func(t *testing.T) testAgent {
				a := newTestAgent(t, ca, pki.KindNode)
				a.register(t, q, a.id, pki.KindNode)
				return a
			},
			setup: func(g *Gateway) {
				g.afterIdentify = func(id uuid.UUID) {
					if _, err := pool.Exec(context.Background(), "DELETE FROM servers WHERE id = $1", id); err != nil {
						panic(err)
					}
				}
			},
			talk: func(t *testing.T, s agentv1.AgentGatewayService_ControlClient) {
				_ = s.Send(helloMsg(&agentv1.Hello{}))
			},
			wantCode: codes.PermissionDenied, wantReject: telemetry.RejectServerDeleted, wantStatus: "deleted",
		},
		{
			name: "certificate revoked between identify and registration",
			prepare: func(t *testing.T) testAgent {
				a := newTestAgent(t, ca, pki.KindNode)
				a.register(t, q, a.id, pki.KindNode)
				return a
			},
			setup: func(g *Gateway) {
				g.afterIdentify = func(id uuid.UUID) {
					if _, err := pool.Exec(context.Background(), "UPDATE agent_certs SET revoked_at = now() WHERE agent_id = $1", id); err != nil {
						panic(err)
					}
				}
			},
			talk: func(t *testing.T, s agentv1.AgentGatewayService_ControlClient) {
				_ = s.Send(helloMsg(&agentv1.Hello{}))
			},
			wantCode: codes.PermissionDenied, wantReject: telemetry.RejectCertificate, wantStatus: "offline",
		},
		{
			name: "cluster agent",
			prepare: func(t *testing.T) testAgent {
				a := newTestAgent(t, ca, pki.KindCluster)
				a.register(t, q, a.id, pki.KindCluster)
				return a
			},
			talk: func(t *testing.T, s agentv1.AgentGatewayService_ControlClient) {
				_ = s.Send(helloMsg(&agentv1.Hello{}))
			},
			wantCode: codes.Unimplemented, wantReject: telemetry.RejectUnsupportedKind, wantStatus: "offline",
		},
		{
			name: "first message is not hello",
			prepare: func(t *testing.T) testAgent {
				a := newTestAgent(t, ca, pki.KindNode)
				a.register(t, q, a.id, pki.KindNode)
				return a
			},
			talk: func(t *testing.T, s agentv1.AgentGatewayService_ControlClient) {
				_ = s.Send(&agentv1.AgentMessage{Msg: &agentv1.AgentMessage_Heartbeat{Heartbeat: &agentv1.Heartbeat{Seq: 1}}})
			},
			wantCode: codes.InvalidArgument, wantReject: telemetry.RejectNoHello, wantStatus: "offline",
		},
		{
			name: "hello timeout",
			prepare: func(t *testing.T) testAgent {
				a := newTestAgent(t, ca, pki.KindNode)
				a.register(t, q, a.id, pki.KindNode)
				return a
			},
			talk:     func(*testing.T, agentv1.AgentGatewayService_ControlClient) {},
			wantCode: codes.InvalidArgument, wantReject: telemetry.RejectNoHello, wantStatus: "offline",
		},
		{
			name: "invalid hello",
			prepare: func(t *testing.T) testAgent {
				a := newTestAgent(t, ca, pki.KindNode)
				a.register(t, q, a.id, pki.KindNode)
				return a
			},
			talk: func(t *testing.T, s agentv1.AgentGatewayService_ControlClient) {
				_ = s.Send(helloMsg(&agentv1.Hello{Capabilities: &agentv1.Capabilities{FileRoots: make([]string, MaxFileRoots+1)}}))
			},
			wantCode: codes.InvalidArgument, wantReject: telemetry.RejectInvalidHello, wantStatus: "offline",
		},
		{
			name: "panel shutting down",
			prepare: func(t *testing.T) testAgent {
				a := newTestAgent(t, ca, pki.KindNode)
				a.register(t, q, a.id, pki.KindNode)
				return a
			},
			setup: func(g *Gateway) { g.Shutdown() },
			talk: func(t *testing.T, s agentv1.AgentGatewayService_ControlClient) {
				_ = s.Send(helloMsg(&agentv1.Hello{}))
			},
			wantCode: codes.Unavailable, wantReject: telemetry.RejectShutdown, wantStatus: "offline",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := tt.prepare(t)
			env := startGateway(t, pool, ca, tt.setup)
			stream, cancel := env.open(t, a)
			defer cancel()
			tt.talk(t, stream)
			st, msgs := recvUntilError(stream)
			if st.Code() != tt.wantCode {
				t.Fatalf("code %v (%s), want %v", st.Code(), st.Message(), tt.wantCode)
			}
			if len(msgs) != 0 {
				t.Fatalf("rejected stream received %d messages", len(msgs))
			}
			if got := testutil.ToFloat64(env.g.tm.AgentConnectionsRejected.WithLabelValues(tt.wantReject)); got != 1 {
				t.Fatalf("connections_rejected_total{reason=%s} = %v", tt.wantReject, got)
			}
			if got := testutil.ToFloat64(env.g.tm.AgentConnections.WithLabelValues("rejected")); got != 1 {
				t.Fatalf("connections_total{rejected} = %v", got)
			}
			if got := serverStatus(t, q, a.id); got != tt.wantStatus {
				t.Fatalf("server status %q, want %q", got, tt.wantStatus)
			}
		})
	}
}

// TestControlAcceptAndReplace connects an agent (with an inventory far above
// MaxInventoryBytes), then a second stream of the same agent: the first one
// ends with reason "replaced" and the server stays online.
func TestControlAcceptAndReplace(t *testing.T) {
	pool := startDB(t)
	q := sqlc.New(pool)
	ca := testCA(t)
	env := startGateway(t, pool, ca, nil)
	a := newTestAgent(t, ca, pki.KindNode)
	a.register(t, q, a.id, pki.KindNode)

	connect := func(t *testing.T) (agentv1.AgentGatewayService_ControlClient, context.CancelFunc) {
		t.Helper()
		stream, cancel := env.open(t, a)
		if err := stream.Send(helloMsg(&agentv1.Hello{AgentVersion: "t", Inventory: &agentv1.Inventory{
			Hostname: "docker01", Interfaces: manyInterfaces(2000),
		}})); err != nil {
			t.Fatal(err)
		}
		m, err := stream.Recv()
		if err != nil || m.GetWelcome().GetAgentId() != a.id.String() {
			t.Fatalf("expected welcome, got %v %v", m, err)
		}
		return stream, cancel
	}

	first, cancel1 := connect(t)
	defer cancel1()
	if got := serverStatus(t, q, a.id); got != "online" {
		t.Fatalf("status after connect %q", got)
	}
	srv, err := q.GetServer(context.Background(), a.id)
	if err != nil {
		t.Fatal(err)
	}
	if len(srv.Inventory) > MaxInventoryBytes {
		t.Fatalf("stored inventory has %d bytes", len(srv.Inventory))
	}
	var inv agentv1.Inventory
	if err := protojson.Unmarshal(srv.Inventory, &inv); err != nil {
		t.Fatal(err)
	}
	if inv.GetHostname() != "docker01" || inv.GetInterfacesOmitted() == 0 || len(inv.GetInterfaces())+int(inv.GetInterfacesOmitted()) != 2000 {
		t.Fatalf("stored inventory: %d interfaces, %d omitted", len(inv.GetInterfaces()), inv.GetInterfacesOmitted())
	}

	second, cancel2 := connect(t)
	defer cancel2()
	st, _ := recvUntilError(first)
	if st.Code() != codes.Aborted || !strings.Contains(st.Message(), errReplaced.Error()) {
		t.Fatalf("first stream ended with %v %q", st.Code(), st.Message())
	}
	waitCounter(t, "disconnects_total{replaced}", func() float64 {
		return testutil.ToFloat64(env.g.tm.AgentDisconnects.WithLabelValues(telemetry.DisconnectReplaced))
	})
	if got := testutil.ToFloat64(env.g.tm.AgentConnections.WithLabelValues("accepted")); got != 2 {
		t.Fatalf("connections_total{accepted} = %v", got)
	}
	if got := serverStatus(t, q, a.id); got != "online" {
		t.Fatalf("status after replacement %q", got)
	}
	if !env.g.IsConnected(a.id) || env.g.ConnectedAgents() != 1 {
		t.Fatal("replacing stream not registered")
	}

	// The agent closes the remaining stream: offline, reason stream_closed.
	if err := second.CloseSend(); err != nil {
		t.Fatal(err)
	}
	waitCounter(t, "disconnects_total{stream_closed}", func() float64 {
		return testutil.ToFloat64(env.g.tm.AgentDisconnects.WithLabelValues(telemetry.DisconnectStreamClosed))
	})
	if got := serverStatus(t, q, a.id); got != "offline" {
		t.Fatalf("status after disconnect %q", got)
	}
}

// TestControlRevokedCertDoesNotEvictLegitAgent verifies that a stream whose
// certificate is revoked after identify cannot replace an existing valid stream.
func TestControlRevokedCertDoesNotEvictLegitAgent(t *testing.T) {
	pool := startDB(t)
	q := sqlc.New(pool)
	ca := testCA(t)
	oldAgent := newTestAgent(t, ca, pki.KindNode)
	oldAgent.register(t, q, oldAgent.id, pki.KindNode)

	newIssued, err := ca.SignAgentCSR(csrPEM(t, oldAgent.key), oldAgent.id, pki.KindNode, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	newCert, err := x509.ParseCertificate(mustPEM(t, newIssued.PEM))
	if err != nil {
		t.Fatal(err)
	}
	if err := q.InsertAgentCert(context.Background(), sqlc.InsertAgentCertParams{
		Serial: newIssued.Serial, AgentID: oldAgent.id, AgentKind: pki.KindNode, NotAfter: newCert.NotAfter,
	}); err != nil {
		t.Fatal(err)
	}
	newAgent := testAgent{id: oldAgent.id, key: oldAgent.key, cert: newCert, serial: newIssued.Serial}

	env := startGateway(t, pool, ca, func(g *Gateway) {
		g.afterIdentify = func(id uuid.UUID) {
			if _, err := pool.Exec(context.Background(), "UPDATE agent_certs SET revoked_at = now() WHERE serial = $1", oldAgent.serial); err != nil {
				panic(err)
			}
		}
	})
	legit, cancelLegit := env.open(t, newAgent)
	defer cancelLegit()
	if err := legit.Send(helloMsg(&agentv1.Hello{AgentVersion: "new"})); err != nil {
		t.Fatal(err)
	}
	if m, err := legit.Recv(); err != nil || m.GetWelcome().GetAgentId() != oldAgent.id.String() {
		t.Fatalf("expected welcome for legitimate agent, got %v %v", m, err)
	}
	// Restore oldAgent unrevoked only long enough for identify, then revoke in afterIdentify.
	if _, err := pool.Exec(context.Background(), "UPDATE agent_certs SET revoked_at = NULL WHERE serial = $1", oldAgent.serial); err != nil {
		t.Fatal(err)
	}
	revokedStream, cancelRevoked := env.open(t, oldAgent)
	defer cancelRevoked()
	if err := revokedStream.Send(helloMsg(&agentv1.Hello{AgentVersion: "old"})); err != nil {
		t.Fatal(err)
	}
	st, _ := recvUntilError(revokedStream)
	if st.Code() != codes.PermissionDenied {
		t.Fatalf("revoked stream ended with %v (%s), want PermissionDenied", st.Code(), st.Message())
	}
	if !env.g.IsConnected(oldAgent.id) || env.g.ConnectedAgents() != 1 {
		t.Fatal("legitimate agent connection was evicted")
	}
	if got := serverStatus(t, q, oldAgent.id); got != "online" {
		t.Fatalf("server status %q, want online", got)
	}
}
