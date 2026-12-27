package conn

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/conngen"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/identity"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/nonce"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/testpki"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func TestBackoff(t *testing.T) {
	tests := []struct {
		name string
		rand float64
		want []time.Duration
	}{
		{"lower bound", 0, []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second}},
		{"upper bound capped at 60s", 0.999999999, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, 60 * time.Second, 60 * time.Second}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := DefaultBackoff()
			b.Rand = func() float64 { return tt.rand }
			for i, want := range tt.want {
				got := b.Next().Round(time.Millisecond)
				if got != want {
					t.Fatalf("attempt %d: got %v want %v", i, got, want)
				}
			}
			b.Reset()
			if got := b.Next().Round(time.Millisecond); got != tt.want[0] {
				t.Fatalf("after reset: %v", got)
			}
		})
	}
	// Many attempts never overflow.
	b := DefaultBackoff()
	for i := 0; i < 1000; i++ {
		if d := b.Next(); d <= 0 || d > 60*time.Second {
			t.Fatalf("attempt %d: %v", i, d)
		}
	}
}

// fakeGateway is a minimal panel gateway for tests.
type fakeGateway struct {
	agentv1.UnimplementedAgentGatewayServiceServer
	conns chan *fakeConn
}

type fakeConn struct {
	in   chan *agentv1.AgentMessage
	out  chan *agentv1.PanelMessage
	done chan struct{}
	// cert is the client certificate the agent connected with.
	cert *x509.Certificate
}

func (g *fakeGateway) Control(stream agentv1.AgentGatewayService_ControlServer) error {
	c := &fakeConn{in: make(chan *agentv1.AgentMessage, 256), out: make(chan *agentv1.PanelMessage, 16), done: make(chan struct{})}
	if p, ok := peer.FromContext(stream.Context()); ok {
		if info, ok := p.AuthInfo.(credentials.TLSInfo); ok && len(info.State.PeerCertificates) > 0 {
			c.cert = info.State.PeerCertificates[0]
		}
	}
	g.conns <- c
	go func() {
		for {
			m, err := stream.Recv()
			if err != nil {
				close(c.in)
				return
			}
			c.in <- m
		}
	}()
	for {
		select {
		case <-stream.Context().Done():
			return nil
		case <-c.done:
			return io.EOF
		case m := <-c.out:
			if err := stream.Send(m); err != nil {
				return err
			}
		}
	}
}

// genHandler answers firewall actions with the connection generation found
// in the action context (as the firewall confirmation reads it), encoded in
// the error text of the result.
type genHandler struct{}

func (genHandler) Capability() config.Capability          { return config.CapabilityNone }
func (genHandler) Validate(*agentv1.ActionEnvelope) error { return nil }
func (genHandler) Execute(ctx context.Context, _ *agentv1.ActionEnvelope, _ actions.ProgressFunc) (*agentv1.ActionResult, error) {
	gen, ok := conngen.FromContext(ctx)
	return nil, fmt.Errorf("generation=%d ok=%v", gen, ok)
}

// nextConn waits for the next control stream.
func nextConn(t *testing.T, gw *fakeGateway) *fakeConn {
	t.Helper()
	select {
	case c := <-gw.conns:
		return c
	case <-time.After(10 * time.Second):
		t.Fatal("timeout waiting for a new control stream")
		return nil
	}
}

// expect waits for the first message matching pred, skipping others.
func (c *fakeConn) expect(t *testing.T, what string, pred func(*agentv1.AgentMessage) bool) *agentv1.AgentMessage {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case m, ok := <-c.in:
			if !ok {
				t.Fatalf("stream closed while waiting for %s", what)
			}
			if pred(m) {
				return m
			}
		case <-timeout:
			t.Fatalf("timeout waiting for %s", what)
		}
	}
}

func TestClientEndToEnd(t *testing.T) {
	ca := testpki.NewCA(t, "ZenitDeck Internal CA")
	const agentID = "0193a1b2-0000-7000-8000-000000000001"
	signPub, signPriv, _ := ed25519.GenerateKey(rand.Reader)

	// Gateway with mTLS, TLS 1.3 only.
	srvCert := ca.ServerCert(t)
	creds := credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{srvCert},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: ca.Pool(),
	})
	gw := &fakeGateway{conns: make(chan *fakeConn, 4)}
	srv := grpc.NewServer(grpc.Creds(creds))
	agentv1.RegisterAgentGatewayServiceServer(srv, gw)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	// Enrolled state: certificate past 2/3 of its lifetime so renewal triggers.
	stateDir := filepath.Join(t.TempDir(), "state")
	store, _ := identity.NewStore(stateDir)
	key, _ := store.GenerateKey()
	certPEM := ca.Issue(t, key.Public(), agentID, time.Now().Add(-2*time.Hour), 3*time.Hour)
	if err := store.SaveCertificate(certPEM); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCABundle(ca.PEM()); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveIdentity(identity.Identity{AgentID: agentID, SigningKeys: []identity.SigningKey{{KeyID: "k1", PublicKey: signPub}}}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Panel = config.Panel{EnrollURL: "https://127.0.0.1", AgentEndpoint: lis.Addr().String(), CAFingerprint: ca.Fingerprint()}
	cfg.Policy.Terminal = false

	nc, err := nonce.Open(filepath.Join(stateDir, nonce.DefaultFile))
	if err != nil {
		t.Fatal(err)
	}
	clock := &Clock{}
	d := actions.NewDispatcher()
	inv := func(context.Context) *agentv1.Inventory { return &agentv1.Inventory{Hostname: "srv1"} }
	actions.RegisterBuiltin(d, clock.Now, inv)
	d.Register("firewall", genHandler{})
	gens := &conngen.Counter{}

	client, err := New(Options{
		Config: cfg, Store: store, Dispatcher: d, Nonces: nc, Clock: clock, Inventory: inv,
		Version: "test", Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Backoff:     &Backoff{Min: 10 * time.Millisecond, Max: 50 * time.Millisecond},
		Generations: gens,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = client.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	conn := <-gw.conns
	hello := conn.expect(t, "hello", func(m *agentv1.AgentMessage) bool { return m.GetHello() != nil }).GetHello()
	if hello.GetAgentVersion() != "test" || hello.GetCapabilities().GetTerminal() || !hello.GetCapabilities().GetFirewall() ||
		hello.GetInventory().GetHostname() != "srv1" || len(hello.GetCapabilities().GetFileRoots()) != 4 {
		t.Fatalf("unexpected hello %v", hello)
	}

	panelOffset := 90 * time.Second
	keySet := func(t *testing.T, priv ed25519.PrivateKey, keyID string, issued time.Time, keys ...*agentv1.SigningKey) *agentv1.SignedKeySet {
		t.Helper()
		sk, err := security.SignKeySet(priv, keyID, &agentv1.SigningKeySet{AgentId: agentID, IssuedAt: timestamppb.New(issued), Keys: keys})
		if err != nil {
			t.Fatal(err)
		}
		return sk
	}
	k1 := &agentv1.SigningKey{KeyId: "k1", PublicKey: signPub}
	welcomeIssued := time.Now()
	conn.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Welcome{Welcome: &agentv1.Welcome{
		AgentId: agentID, PanelTime: timestamppb.New(time.Now().Add(panelOffset)), HeartbeatIntervalSeconds: 1,
		SignedSigningKeys: keySet(t, signPriv, "k1", welcomeIssued, k1),
	}}}

	conn.expect(t, "clock skew event", func(m *agentv1.AgentMessage) bool { return m.GetEvent().GetKind() == "clock_skew" })
	csr := conn.expect(t, "certificate request", func(m *agentv1.AgentMessage) bool { return m.GetCertificateRequest() != nil })
	conn.expect(t, "heartbeat", func(m *agentv1.AgentMessage) bool { return m.GetHeartbeat().GetSeq() > 0 })

	// Signed actions are evaluated against the panel clock (offset applied).
	panelNow := time.Now().Add(panelOffset)
	newEnv := func(id string, mod func(*agentv1.ActionEnvelope)) *agentv1.SignedAction {
		n := make([]byte, 16)
		_, _ = rand.Read(n)
		e := &agentv1.ActionEnvelope{
			ActionId: id, AgentId: agentID, Nonce: n, RequestedBy: "alice", AuditId: "audit-" + id,
			IssuedAt: timestamppb.New(panelNow), ExpiresAt: timestamppb.New(panelNow.Add(time.Minute)),
			Action: &agentv1.ActionEnvelope_Ping{Ping: &agentv1.PingAction{Payload: "pong?"}},
		}
		if mod != nil {
			mod(e)
		}
		sa, err := security.SignAction(signPriv, "k1", e)
		if err != nil {
			t.Fatal(err)
		}
		return sa
	}
	ping := newEnv("a1", nil)

	steps := []struct {
		name       string
		action     *agentv1.SignedAction
		wantStatus agentv1.AckStatus
		wantReason string
		check      func(t *testing.T, r *agentv1.ActionResult)
	}{
		{name: "ping accepted", action: ping, wantStatus: agentv1.AckStatus_ACK_STATUS_ACCEPTED, check: func(t *testing.T, r *agentv1.ActionResult) {
			if r.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_OK || r.GetPing().GetPayload() != "pong?" {
				t.Fatalf("result %v", r)
			}
			if skew := r.GetPing().GetAgentTime().AsTime().Sub(time.Now().Add(panelOffset)); skew > 5*time.Second || skew < -5*time.Second {
				t.Fatalf("agent time not corrected: %v", skew)
			}
		}},
		{name: "replay rejected", action: ping, wantStatus: agentv1.AckStatus_ACK_STATUS_REJECTED, wantReason: actions.ReasonReplay},
		{name: "wrong agent rejected", action: newEnv("a2", func(e *agentv1.ActionEnvelope) { e.AgentId = "other" }),
			wantStatus: agentv1.AckStatus_ACK_STATUS_REJECTED, wantReason: actions.ReasonWrongAgent},
		{name: "action carries the session generation", action: newEnv("g1", func(e *agentv1.ActionEnvelope) {
			e.Action = &agentv1.ActionEnvelope_Firewall{Firewall: &agentv1.FirewallAction{}}
		}), wantStatus: agentv1.AckStatus_ACK_STATUS_ACCEPTED, check: func(t *testing.T, r *agentv1.ActionResult) {
			if want := fmt.Sprintf("generation=%d ok=true", gens.Current()); gens.Current() != 1 || !strings.Contains(r.GetError(), want) {
				t.Fatalf("result %v, want %q (first session)", r, want)
			}
		}},
		{name: "inventory accepted", action: newEnv("a3", func(e *agentv1.ActionEnvelope) {
			e.Action = &agentv1.ActionEnvelope_Inventory{Inventory: &agentv1.InventoryAction{}}
		}), wantStatus: agentv1.AckStatus_ACK_STATUS_ACCEPTED, check: func(t *testing.T, r *agentv1.ActionResult) {
			if r.GetInventory().GetHostname() != "srv1" {
				t.Fatalf("result %v", r)
			}
		}},
	}
	for _, st := range steps {
		t.Run(st.name, func(t *testing.T) {
			conn.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Action{Action: st.action}}
			ack := conn.expect(t, "ack", func(m *agentv1.AgentMessage) bool { return m.GetActionAck() != nil }).GetActionAck()
			if ack.GetStatus() != st.wantStatus || ack.GetReason() != st.wantReason {
				t.Fatalf("ack %v", ack)
			}
			if st.check != nil {
				res := conn.expect(t, "result", func(m *agentv1.AgentMessage) bool { return m.GetActionResult() != nil }).GetActionResult()
				st.check(t, res)
			}
		})
	}

	// Certificate renewal: answer the CSR, the agent stores the new certificate.
	newCert := ca.SignCSR(t, csr.GetCertificateRequest().GetCsrPem(), agentID, time.Now().Add(-time.Minute), 90*24*time.Hour)
	conn.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_CertificateRenewal{CertificateRenewal: &agentv1.CertificateRenewal{
		CertificatePem: newCert, CaBundlePem: ca.PEM(),
	}}}
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := store.LoadCertificate()
		if err == nil && time.Until(c.NotAfter) > 80*24*time.Hour {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("renewed certificate not stored")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The agent ends the session and reconnects with the renewed certificate.
	conn = nextConn(t, gw)
	if conn.cert == nil || time.Until(conn.cert.NotAfter) < 80*24*time.Hour {
		t.Fatalf("reconnected with certificate %v, want the renewed one", conn.cert)
	}
	conn.expect(t, "hello after renewal", func(m *agentv1.AgentMessage) bool { return m.GetHello() != nil })
	conn.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Welcome{Welcome: &agentv1.Welcome{
		AgentId: agentID, PanelTime: timestamppb.New(time.Now().Add(panelOffset)), HeartbeatIntervalSeconds: 1,
	}}}
	conn.expect(t, "heartbeat after renewal", func(m *agentv1.AgentMessage) bool { return m.GetHeartbeat() != nil })

	// Signing key rotation via SigningKeysUpdate: only sets signed by a trusted
	// key, addressed to this agent and not older than the last accepted set are
	// installed. Each step is followed by a ping so the update has been processed.
	newPub, newPriv, _ := ed25519.GenerateKey(rand.Reader)
	k2 := &agentv1.SigningKey{KeyId: "k2", PublicKey: newPub}
	rotations := []struct {
		name     string
		set      func(t *testing.T) *agentv1.SignedKeySet
		wantKeys []string
	}{
		{"signed by unknown key ignored", func(t *testing.T) *agentv1.SignedKeySet {
			return keySet(t, newPriv, "k2", time.Now(), k1, k2)
		}, []string{"k1"}},
		{"forged signature ignored", func(t *testing.T) *agentv1.SignedKeySet {
			return keySet(t, newPriv, "k1", time.Now(), k2)
		}, []string{"k1"}},
		{"other agent ignored", func(t *testing.T) *agentv1.SignedKeySet {
			sk, err := security.SignKeySet(signPriv, "k1", &agentv1.SigningKeySet{AgentId: "other", IssuedAt: timestamppb.Now(), Keys: []*agentv1.SigningKey{k1, k2}})
			if err != nil {
				t.Fatal(err)
			}
			return sk
		}, []string{"k1"}},
		{"older than accepted set ignored", func(t *testing.T) *agentv1.SignedKeySet {
			return keySet(t, signPriv, "k1", welcomeIssued.Add(-time.Hour), k1, k2)
		}, []string{"k1"}},
		{"signed by trusted key installed", func(t *testing.T) *agentv1.SignedKeySet {
			return keySet(t, signPriv, "k1", time.Now(), k1, k2)
		}, []string{"k1", "k2"}},
		{"new key retires old key", func(t *testing.T) *agentv1.SignedKeySet {
			return keySet(t, newPriv, "k2", time.Now().Add(time.Second), k2)
		}, []string{"k2"}},
	}
	for i, rt := range rotations {
		t.Run(rt.name, func(t *testing.T) {
			conn.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_SigningKeysUpdate{SigningKeysUpdate: &agentv1.SigningKeysUpdate{
				SignedSigningKeys: rt.set(t),
			}}}
			// Sync: an action signed with an expected key is answered after the update.
			n := make([]byte, 16)
			_, _ = rand.Read(n)
			e := &agentv1.ActionEnvelope{
				ActionId: fmt.Sprintf("sync-%d", i), AgentId: agentID, Nonce: n,
				IssuedAt: timestamppb.New(panelNow), ExpiresAt: timestamppb.New(panelNow.Add(time.Minute)),
				Action: &agentv1.ActionEnvelope_Ping{Ping: &agentv1.PingAction{}},
			}
			syncPriv, syncKey := signPriv, "k1"
			if rt.wantKeys[0] != "k1" {
				syncPriv, syncKey = newPriv, "k2"
			}
			sa, err := security.SignAction(syncPriv, syncKey, e)
			if err != nil {
				t.Fatal(err)
			}
			conn.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Action{Action: sa}}
			conn.expect(t, "sync ack", func(m *agentv1.AgentMessage) bool { return m.GetActionAck().GetActionId() == e.ActionId })
			id, err := store.LoadIdentity()
			if err != nil {
				t.Fatal(err)
			}
			got := make([]string, 0, len(id.SigningKeys))
			for _, k := range id.SigningKeys {
				got = append(got, k.KeyID)
			}
			if fmt.Sprint(got) != fmt.Sprint(rt.wantKeys) {
				t.Fatalf("persisted keys %v, want %v", got, rt.wantKeys)
			}
		})
	}

	// Reconnect: the panel drops the stream, the agent reconnects with the renewed certificate.
	close(conn.done)
	conn2 := nextConn(t, gw)
	conn2.expect(t, "hello after reconnect", func(m *agentv1.AgentMessage) bool { return m.GetHello() != nil })
	conn2.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Welcome{Welcome: &agentv1.Welcome{
		AgentId: agentID, PanelTime: timestamppb.Now(), HeartbeatIntervalSeconds: 1,
	}}}
	conn2.expect(t, "heartbeat after reconnect", func(m *agentv1.AgentMessage) bool { return m.GetHeartbeat() != nil })
	// Every session has a new generation (initial, after renewal, now).
	t.Run("action after reconnect carries the new generation", func(t *testing.T) {
		n := make([]byte, 16)
		_, _ = rand.Read(n)
		e := &agentv1.ActionEnvelope{
			ActionId: "g2", AgentId: agentID, Nonce: n,
			IssuedAt: timestamppb.Now(), ExpiresAt: timestamppb.New(time.Now().Add(time.Minute)),
			Action: &agentv1.ActionEnvelope_Firewall{Firewall: &agentv1.FirewallAction{}},
		}
		sa, err := security.SignAction(newPriv, "k2", e)
		if err != nil {
			t.Fatal(err)
		}
		conn2.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Action{Action: sa}}
		res := conn2.expect(t, "result", func(m *agentv1.AgentMessage) bool { return m.GetActionResult().GetActionId() == "g2" }).GetActionResult()
		if !strings.Contains(res.GetError(), "generation=3 ok=true") || gens.Current() != 3 {
			t.Fatalf("result %v, generation counter %d, want 3", res, gens.Current())
		}
	})

	// panel_time is not authenticated: an offset beyond the maximum correction
	// is reported but not applied to signed actions, so an old (captured)
	// action cannot be brought back into its validity window.
	close(conn2.done)
	conn3 := nextConn(t, gw)
	conn3.expect(t, "hello after second reconnect", func(m *agentv1.AgentMessage) bool { return m.GetHello() != nil })
	past := time.Now().Add(-72 * time.Hour)
	conn3.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Welcome{Welcome: &agentv1.Welcome{
		AgentId: agentID, PanelTime: timestamppb.New(past), HeartbeatIntervalSeconds: 1,
	}}}
	skewEv := conn3.expect(t, "clock skew event", func(m *agentv1.AgentMessage) bool { return m.GetEvent().GetKind() == "clock_skew" }).GetEvent()
	if skewEv.GetAttributes()["actions_corrected"] != "false" {
		t.Fatalf("clock_skew event %v, want actions_corrected=false", skewEv)
	}
	timed := []struct {
		name       string
		issued     time.Time
		wantStatus agentv1.AckStatus
		wantReason string
	}{
		{"action from the claimed panel time rejected", past, agentv1.AckStatus_ACK_STATUS_REJECTED, actions.ReasonExpired},
		{"current action checked against local clock", time.Now(), agentv1.AckStatus_ACK_STATUS_ACCEPTED, ""},
	}
	for i, tc := range timed {
		t.Run(tc.name, func(t *testing.T) {
			n := make([]byte, 16)
			_, _ = rand.Read(n)
			e := &agentv1.ActionEnvelope{
				ActionId: fmt.Sprintf("timed-%d", i), AgentId: agentID, Nonce: n,
				IssuedAt: timestamppb.New(tc.issued), ExpiresAt: timestamppb.New(tc.issued.Add(time.Minute)),
				Action: &agentv1.ActionEnvelope_Ping{Ping: &agentv1.PingAction{}},
			}
			sa, err := security.SignAction(newPriv, "k2", e)
			if err != nil {
				t.Fatal(err)
			}
			conn3.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Action{Action: sa}}
			ack := conn3.expect(t, "ack", func(m *agentv1.AgentMessage) bool { return m.GetActionAck().GetActionId() == e.ActionId }).GetActionAck()
			if ack.GetStatus() != tc.wantStatus || ack.GetReason() != tc.wantReason {
				t.Fatalf("ack %v", ack)
			}
		})
	}

	// The replay cache survives a restart of the agent.
	nc2, err := nonce.Open(filepath.Join(stateDir, nonce.DefaultFile))
	if err != nil {
		t.Fatal(err)
	}
	if nc2.Len() < 2 {
		t.Fatalf("persisted nonces: %d", nc2.Len())
	}
}

func TestClockActionNow(t *testing.T) {
	tests := []struct {
		name          string
		limit         *time.Duration // nil: not set (default)
		offset        time.Duration
		wantCorrected bool
	}{
		{"default limit, small offset", nil, 90 * time.Second, true},
		{"default limit, large offset", nil, -72 * time.Hour, false},
		{"configured limit, within", ptr(time.Hour), -59 * time.Minute, true},
		{"configured limit, beyond", ptr(time.Hour), 61 * time.Minute, false},
		{"correction disabled", ptr(time.Duration(0)), time.Second, false},
		{"correction disabled, no offset", ptr(time.Duration(0)), 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Clock{}
			if tt.limit != nil {
				c = NewClock(*tt.limit)
			}
			c.SetOffset(tt.offset)
			if got := c.ActionCorrected(); got != tt.wantCorrected {
				t.Fatalf("ActionCorrected = %v, want %v", got, tt.wantCorrected)
			}
			want := time.Now()
			if tt.wantCorrected {
				want = want.Add(tt.offset)
			}
			if d := c.ActionNow().Sub(want); d > time.Second || d < -time.Second {
				t.Fatalf("ActionNow off by %v", d)
			}
			// Now (timestamps) always applies the offset.
			if d := c.Now().Sub(time.Now().Add(tt.offset)); d > time.Second || d < -time.Second {
				t.Fatalf("Now off by %v", d)
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

func TestWelcomeForOtherAgentDisconnects(t *testing.T) {
	ca := testpki.NewCA(t, "ca")
	signPub, _, _ := ed25519.GenerateKey(rand.Reader)
	creds := credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{ca.ServerCert(t)},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: ca.Pool(),
	})
	gw := &fakeGateway{conns: make(chan *fakeConn, 4)}
	srv := grpc.NewServer(grpc.Creds(creds))
	agentv1.RegisterAgentGatewayServiceServer(srv, gw)
	lis, _ := net.Listen("tcp", "127.0.0.1:0")
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	store, _ := identity.NewStore(t.TempDir())
	key, _ := store.GenerateKey()
	_ = store.SaveCertificate(ca.Issue(t, key.Public(), "me", time.Now().Add(-time.Minute), 90*24*time.Hour))
	_ = store.SaveCABundle(ca.PEM())
	_ = store.SaveIdentity(identity.Identity{AgentID: "me", SigningKeys: []identity.SigningKey{{KeyID: "k1", PublicKey: signPub}}})
	cfg := config.Default()
	cfg.Panel = config.Panel{EnrollURL: "https://127.0.0.1", AgentEndpoint: lis.Addr().String(), CAFingerprint: ca.Fingerprint()}
	nc, _ := nonce.Open("")
	client, err := New(Options{
		Config: cfg, Store: store, Dispatcher: actions.NewDispatcher(), Nonces: nc,
		Inventory: func(context.Context) *agentv1.Inventory { return &agentv1.Inventory{} },
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := client.session(context.Background())
		result <- err
	}()
	conn := <-gw.conns
	conn.expect(t, "hello", func(m *agentv1.AgentMessage) bool { return m.GetHello() != nil })
	conn.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Welcome{Welcome: &agentv1.Welcome{AgentId: "someone-else"}}}
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("expected error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("session did not end")
	}
}

// TestReconnectAfterRenewal checks that a stored renewal ends the session and
// the agent reconnects at once with the new certificate, even with a long
// reconnect backoff.
func TestReconnectAfterRenewal(t *testing.T) {
	ca := testpki.NewCA(t, "ca")
	const agentID = "0193a1b2-0000-7000-8000-000000000002"
	signPub, _, _ := ed25519.GenerateKey(rand.Reader)
	creds := credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{ca.ServerCert(t)},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: ca.Pool(),
	})
	gw := &fakeGateway{conns: make(chan *fakeConn, 4)}
	srv := grpc.NewServer(grpc.Creds(creds))
	agentv1.RegisterAgentGatewayServiceServer(srv, gw)
	lis, _ := net.Listen("tcp", "127.0.0.1:0")
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	store, _ := identity.NewStore(t.TempDir())
	key, _ := store.GenerateKey()
	// Past two thirds of its lifetime: the agent asks for a renewal at once.
	_ = store.SaveCertificate(ca.Issue(t, key.Public(), agentID, time.Now().Add(-2*time.Hour), 3*time.Hour))
	_ = store.SaveCABundle(ca.PEM())
	_ = store.SaveIdentity(identity.Identity{AgentID: agentID, SigningKeys: []identity.SigningKey{{KeyID: "k1", PublicKey: signPub}}})
	cfg := config.Default()
	cfg.Panel = config.Panel{EnrollURL: "https://127.0.0.1", AgentEndpoint: lis.Addr().String(), CAFingerprint: ca.Fingerprint()}
	nc, _ := nonce.Open("")
	client, err := New(Options{
		Config: cfg, Store: store, Dispatcher: actions.NewDispatcher(), Nonces: nc,
		Inventory: func(context.Context) *agentv1.Inventory { return &agentv1.Inventory{} },
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Backoff:   &Backoff{Min: time.Hour, Max: time.Hour},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = client.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	tests := []struct {
		name      string
		renewal   func(csr []byte) *agentv1.CertificateRenewal
		reconnect bool
	}{
		{"invalid renewal keeps the session", func([]byte) *agentv1.CertificateRenewal {
			return &agentv1.CertificateRenewal{CertificatePem: []byte("garbage")}
		}, false},
		{"stored renewal reconnects at once", func(csr []byte) *agentv1.CertificateRenewal {
			return &agentv1.CertificateRenewal{
				CertificatePem: ca.SignCSR(t, csr, agentID, time.Now().Add(-time.Minute), 90*24*time.Hour), CaBundlePem: ca.PEM(),
			}
		}, true},
	}
	conn := nextConn(t, gw)
	conn.expect(t, "hello", func(m *agentv1.AgentMessage) bool { return m.GetHello() != nil })
	conn.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Welcome{Welcome: &agentv1.Welcome{
		AgentId: agentID, PanelTime: timestamppb.Now(), HeartbeatIntervalSeconds: 1,
	}}}
	csr := conn.expect(t, "certificate request", func(m *agentv1.AgentMessage) bool { return m.GetCertificateRequest() != nil }).
		GetCertificateRequest().GetCsrPem()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_CertificateRenewal{CertificateRenewal: tt.renewal(csr)}}
			if !tt.reconnect {
				// The session stays up: heartbeats keep coming on it.
				conn.expect(t, "heartbeat", func(m *agentv1.AgentMessage) bool { return m.GetHeartbeat() != nil })
				conn.expect(t, "another heartbeat", func(m *agentv1.AgentMessage) bool { return m.GetHeartbeat() != nil })
				select {
				case <-gw.conns:
					t.Fatal("agent reconnected after an invalid renewal")
				default:
				}
				return
			}
			start := time.Now()
			next := nextConn(t, gw)
			if d := time.Since(start); d > 5*time.Second {
				t.Fatalf("reconnect took %s", d)
			}
			if next.cert == nil || time.Until(next.cert.NotAfter) < 80*24*time.Hour {
				t.Fatalf("reconnected with %v, want the renewed certificate", next.cert)
			}
			next.expect(t, "hello on the new connection", func(m *agentv1.AgentMessage) bool { return m.GetHello() != nil })
		})
	}
}

// TestDescribeStreamError checks that only a rejected certificate produces
// the re-enroll hint; an unavailable panel (e.g. database outage) does not.
func TestDescribeStreamError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantHint bool
	}{
		{"certificate rejected", status.Error(codes.PermissionDenied, "certificate not accepted"), true},
		{"panel unavailable", status.Error(codes.Unavailable, "panel temporarily unavailable, retry later"), false},
		{"wrapped unavailable", fmt.Errorf("send hello: %w", status.Error(codes.Unavailable, "x")), false},
		{"transport error", errors.New("connection refused"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			c := &Client{log: slog.New(slog.NewTextHandler(&buf, nil))}
			if got := c.describeStreamError(tt.err); !errors.Is(got, tt.err) {
				t.Fatalf("error changed: %v", got)
			}
			if hint := strings.Contains(buf.String(), "enroll --force"); hint != tt.wantHint {
				t.Fatalf("re-enroll hint = %v, want %v (log: %s)", hint, tt.wantHint, buf.String())
			}
		})
	}
}

func TestActionConcurrencyBound(t *testing.T) {
	ca := testpki.NewCA(t, "ca")
	const agentID = "0193a1b2-0000-7000-8000-000000000099"
	signPub, signPriv, _ := ed25519.GenerateKey(rand.Reader)
	creds := credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{ca.ServerCert(t)},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: ca.Pool(),
	})
	gw := &fakeGateway{conns: make(chan *fakeConn, 4)}
	srv := grpc.NewServer(grpc.Creds(creds))
	agentv1.RegisterAgentGatewayServiceServer(srv, gw)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	store, _ := identity.NewStore(t.TempDir())
	key, _ := store.GenerateKey()
	_ = store.SaveCertificate(ca.Issue(t, key.Public(), agentID, time.Now().Add(-time.Minute), 90*24*time.Hour))
	_ = store.SaveCABundle(ca.PEM())
	_ = store.SaveIdentity(identity.Identity{AgentID: agentID, SigningKeys: []identity.SigningKey{{KeyID: "k1", PublicKey: signPub}}})
	cfg := config.Default()
	cfg.Panel = config.Panel{EnrollURL: "https://127.0.0.1", AgentEndpoint: lis.Addr().String(), CAFingerprint: ca.Fingerprint()}

	h := blockingPing{started: make(chan string, 4), release: make(chan struct{})}
	d := actions.NewDispatcher()
	d.Register("ping", h)
	nc, _ := nonce.Open("")
	client, err := New(Options{
		Config: cfg, Store: store, Dispatcher: d, Nonces: nc,
		Inventory:            func(context.Context) *agentv1.Inventory { return &agentv1.Inventory{} },
		Logger:               slog.New(slog.NewTextHandler(io.Discard, nil)),
		MaxConcurrentActions: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = client.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	conn := nextConn(t, gw)
	conn.expect(t, "hello", func(m *agentv1.AgentMessage) bool { return m.GetHello() != nil })
	conn.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Welcome{Welcome: &agentv1.Welcome{
		AgentId: agentID, PanelTime: timestamppb.Now(), HeartbeatIntervalSeconds: 60,
	}}}

	sign := func(id string) *agentv1.SignedAction {
		n := make([]byte, 16)
		_, _ = rand.Read(n)
		sa, err := security.SignAction(signPriv, "k1", &agentv1.ActionEnvelope{
			ActionId: id, AgentId: agentID, Nonce: n,
			IssuedAt: timestamppb.Now(), ExpiresAt: timestamppb.New(time.Now().Add(time.Minute)),
			Action: &agentv1.ActionEnvelope_Ping{Ping: &agentv1.PingAction{}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return sa
	}

	for _, id := range []string{"c1", "c2"} {
		conn.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Action{Action: sign(id)}}
		ack := conn.expect(t, "ack "+id, func(m *agentv1.AgentMessage) bool { return m.GetActionAck().GetActionId() == id }).GetActionAck()
		if ack.GetStatus() != agentv1.AckStatus_ACK_STATUS_ACCEPTED {
			t.Fatalf("expected %s accepted, got %v", id, ack)
		}
		<-h.started
	}

	// Third concurrent action is rejected immediately without blocking readLoop.
	conn.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Action{Action: sign("c3")}}
	ack := conn.expect(t, "ack c3", func(m *agentv1.AgentMessage) bool { return m.GetActionAck().GetActionId() == "c3" }).GetActionAck()
	if ack.GetStatus() != agentv1.AckStatus_ACK_STATUS_REJECTED || !strings.Contains(ack.GetReason(), "concurrent") {
		t.Fatalf("expected c3 rejected for concurrency limit, got %v", ack)
	}

	// Cancel c1; readLoop stays responsive and frees a slot for c4.
	conn.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Cancel{Cancel: &agentv1.Cancel{ActionId: "c1"}}}
	conn.expect(t, "c1 canceled", func(m *agentv1.AgentMessage) bool { return m.GetActionResult().GetActionId() == "c1" })
	deadline := time.Now().Add(5 * time.Second)
	for len(client.actionSem) >= 2 {
		if time.Now().After(deadline) {
			t.Fatal("semaphore slot was not released after cancel")
		}
		time.Sleep(10 * time.Millisecond)
	}
	conn.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Action{Action: sign("c4")}}
	ack4 := conn.expect(t, "ack c4", func(m *agentv1.AgentMessage) bool { return m.GetActionAck().GetActionId() == "c4" }).GetActionAck()
	if ack4.GetStatus() != agentv1.AckStatus_ACK_STATUS_ACCEPTED {
		t.Fatalf("expected c4 accepted after slot released, got %v", ack4)
	}
	<-h.started
	close(h.release)
}
