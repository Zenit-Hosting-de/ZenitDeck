package conn

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/identity"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/nonce"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/testpki"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

var quietLog = slog.New(slog.NewTextHandler(io.Discard, nil))

func result(id string, payload int) *agentv1.ActionResult {
	return &agentv1.ActionResult{ActionId: id, Status: agentv1.ResultStatus_RESULT_STATUS_OK,
		Result: &agentv1.ActionResult_Ping{Ping: &agentv1.PingResult{Payload: strings.Repeat("x", payload)}}}
}

func TestOutbox(t *testing.T) {
	tests := []struct {
		name        string
		maxEntries  int
		maxBytes    int64
		prepare     func(t *testing.T, dir string)
		put         []*agentv1.ActionResult
		wantPutErr  []bool
		wantIDs     []string
		wantDropped uint64
		wantQuarant int
	}{
		{name: "results kept in order", maxEntries: 10, maxBytes: 1 << 20,
			put: []*agentv1.ActionResult{result("a", 1), result("b", 1), result("c", 1)}, wantIDs: []string{"a", "b", "c"}},
		{name: "entry limit drops the oldest", maxEntries: 2, maxBytes: 1 << 20,
			put: []*agentv1.ActionResult{result("a", 1), result("b", 1), result("c", 1)}, wantIDs: []string{"b", "c"}, wantDropped: 1},
		{name: "byte limit drops the oldest", maxEntries: 10, maxBytes: 250,
			put: []*agentv1.ActionResult{result("a", 100), result("b", 100), result("c", 100)}, wantIDs: []string{"b", "c"}, wantDropped: 1},
		{name: "result larger than the outbox is refused", maxEntries: 10, maxBytes: 100,
			put: []*agentv1.ActionResult{result("a", 10), result("huge", 200)}, wantPutErr: []bool{false, true}, wantIDs: []string{"a"}, wantDropped: 1},
		{name: "unsafe action id is sanitized", maxEntries: 10, maxBytes: 1 << 20,
			put: []*agentv1.ActionResult{result("../../etc/passwd", 1)}, wantIDs: []string{"../../etc/passwd"}},
		{name: "corrupt file is quarantined", maxEntries: 10, maxBytes: 1 << 20,
			prepare: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, fileName(1, "broken")), []byte{0xff, 0xff, 0xff}, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			put: []*agentv1.ActionResult{result("a", 1)}, wantIDs: []string{"a"}, wantQuarant: 1},
		{name: "file without action id is quarantined", maxEntries: 10, maxBytes: 1 << 20,
			prepare: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, fileName(1, "empty")), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantQuarant: 1},
		{name: "temporary files and other names are ignored", maxEntries: 10, maxBytes: 1 << 20,
			prepare: func(t *testing.T, dir string) {
				for _, n := range []string{".x.pb.tmp-1", "notes.txt"} {
					if err := os.WriteFile(filepath.Join(dir, n), []byte("junk"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			},
			put: []*agentv1.ActionResult{result("a", 1)}, wantIDs: []string{"a"}},
		{name: "sequence continues after reopening", maxEntries: 10, maxBytes: 1 << 20,
			prepare: func(t *testing.T, dir string) {
				ob, err := OpenOutbox(dir, 10, 1<<20, quietLog)
				if err != nil {
					t.Fatal(err)
				}
				for _, id := range []string{"old1", "old2"} {
					if err := ob.Put(result(id, 1)); err != nil {
						t.Fatal(err)
					}
				}
			},
			put: []*agentv1.ActionResult{result("new", 1)}, wantIDs: []string{"old1", "old2", "new"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), OutboxDir)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if tt.prepare != nil {
				tt.prepare(t, dir)
			}
			ob, err := OpenOutbox(dir, tt.maxEntries, tt.maxBytes, quietLog)
			if err != nil {
				t.Fatal(err)
			}
			for i, r := range tt.put {
				err := ob.Put(r)
				wantErr := tt.wantPutErr != nil && tt.wantPutErr[i]
				if (err != nil) != wantErr {
					t.Fatalf("Put(%s): %v, wantErr %v", r.GetActionId(), err, wantErr)
				}
			}
			entries, err := ob.Entries()
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, e := range entries {
				ids = append(ids, e.Result.GetActionId())
				if strings.ContainsAny(strings.TrimSuffix(e.Name, ".pb"), "/.") {
					t.Errorf("unsafe file name %q", e.Name)
				}
				info, err := os.Stat(filepath.Join(dir, e.Name))
				if err != nil || info.Mode().Perm() != 0o600 {
					t.Errorf("file %s: %v %v", e.Name, info, err)
				}
			}
			if strings.Join(ids, ",") != strings.Join(tt.wantIDs, ",") {
				t.Fatalf("entries %v, want %v", ids, tt.wantIDs)
			}
			if got := ob.TakeDropped(); got != tt.wantDropped {
				t.Fatalf("dropped %d, want %d", got, tt.wantDropped)
			}
			if ob.TakeDropped() != 0 {
				t.Fatal("TakeDropped does not reset the counter")
			}
			q, _ := os.ReadDir(filepath.Join(dir, quarantineDir))
			if len(q) != tt.wantQuarant {
				t.Fatalf("%d quarantined files, want %d", len(q), tt.wantQuarant)
			}
			for _, e := range entries {
				if err := ob.Remove(e.Name); err != nil {
					t.Fatal(err)
				}
			}
			if rest, _ := ob.Entries(); len(rest) != 0 {
				t.Fatalf("%d entries left after Remove", len(rest))
			}
		})
	}
}

// blockingPing is a ping handler that waits until release is closed or its
// context ends.
type blockingPing struct {
	started chan string
	release chan struct{}
}

func (blockingPing) Capability() config.Capability          { return config.CapabilityNone }
func (blockingPing) Validate(*agentv1.ActionEnvelope) error { return nil }
func (h blockingPing) Execute(ctx context.Context, env *agentv1.ActionEnvelope, _ actions.ProgressFunc) (*agentv1.ActionResult, error) {
	h.started <- env.GetActionId()
	select {
	case <-h.release:
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_Ping{Ping: &agentv1.PingResult{Payload: "done"}}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type outboxEnv struct {
	gw       *fakeGateway
	signPriv ed25519.PrivateKey
	newAgent func(t *testing.T) *Client
	outbox   *Outbox
	handler  blockingPing
}

func newOutboxEnv(t *testing.T) *outboxEnv {
	t.Helper()
	ca := testpki.NewCA(t, "ca")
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

	stateDir := t.TempDir()
	store, _ := identity.NewStore(stateDir)
	key, _ := store.GenerateKey()
	_ = store.SaveCertificate(ca.Issue(t, key.Public(), "me", time.Now().Add(-time.Minute), 90*24*time.Hour))
	_ = store.SaveCABundle(ca.PEM())
	_ = store.SaveIdentity(identity.Identity{AgentID: "me", SigningKeys: []identity.SigningKey{{KeyID: "k1", PublicKey: signPub}}})
	cfg := config.Default()
	cfg.Panel = config.Panel{EnrollURL: "https://127.0.0.1", AgentEndpoint: lis.Addr().String(), CAFingerprint: ca.Fingerprint()}
	ob, err := OpenOutbox(filepath.Join(stateDir, OutboxDir), 16, 1<<20, quietLog)
	if err != nil {
		t.Fatal(err)
	}
	env := &outboxEnv{gw: gw, signPriv: signPriv, outbox: ob,
		handler: blockingPing{started: make(chan string, 4), release: make(chan struct{})}}
	env.newAgent = func(t *testing.T) *Client {
		d := actions.NewDispatcher()
		d.Register("ping", env.handler)
		nc, _ := nonce.Open("")
		client, err := New(Options{
			Config: cfg, Store: store, Dispatcher: d, Nonces: nc,
			Inventory: func(context.Context) *agentv1.Inventory { return &agentv1.Inventory{} },
			Logger:    quietLog,
			Backoff:   &Backoff{Min: 10 * time.Millisecond, Max: 50 * time.Millisecond},
			Outbox:    ob,
		})
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	return env
}

// connect waits for the next connection of the agent and welcomes it.
func (e *outboxEnv) connect(t *testing.T) *fakeConn {
	t.Helper()
	var c *fakeConn
	select {
	case c = <-e.gw.conns:
	case <-time.After(10 * time.Second):
		t.Fatal("agent did not connect")
	}
	c.expect(t, "hello", func(m *agentv1.AgentMessage) bool { return m.GetHello() != nil })
	c.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Welcome{Welcome: &agentv1.Welcome{
		AgentId: "me", PanelTime: timestamppb.Now(), HeartbeatIntervalSeconds: 60,
	}}}
	return c
}

func (e *outboxEnv) startAction(t *testing.T, c *fakeConn, id string) {
	t.Helper()
	n := make([]byte, 16)
	_, _ = rand.Read(n)
	sa, err := security.SignAction(e.signPriv, "k1", &agentv1.ActionEnvelope{
		ActionId: id, AgentId: "me", Nonce: n,
		IssuedAt: timestamppb.Now(), ExpiresAt: timestamppb.New(time.Now().Add(time.Minute)),
		Action: &agentv1.ActionEnvelope_Ping{Ping: &agentv1.PingAction{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Action{Action: sa}}
	ack := c.expect(t, "ack", func(m *agentv1.AgentMessage) bool { return m.GetActionAck() != nil }).GetActionAck()
	if ack.GetStatus() != agentv1.AckStatus_ACK_STATUS_ACCEPTED {
		t.Fatalf("ack %v", ack)
	}
	<-e.handler.started
}

func waitOutbox(t *testing.T, ob *Outbox, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		entries, err := ob.Entries()
		if err == nil && len(entries) == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("outbox has %d entries, want %d (%v)", len(entries), n, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestResultOutbox checks that results of actions that finish while the
// panel is unreachable are delivered right after the next Welcome.
func TestResultOutbox(t *testing.T) {
	tests := []struct {
		name string
		// disrupt interrupts the connection while the action runs and returns
		// the client that will deliver the result.
		disrupt    func(t *testing.T, e *outboxEnv, c *fakeConn, stop func()) *Client
		wantStatus agentv1.ResultStatus
	}{
		{"finished while disconnected", func(t *testing.T, e *outboxEnv, c *fakeConn, _ func()) *Client {
			close(c.done)
			// The agent is reconnecting (Hello sent, no Welcome yet): the
			// old session is gone, so the result goes to the outbox.
			next := <-e.gw.conns
			e.gw.conns <- next
			close(e.handler.release)
			waitOutbox(t, e.outbox, 1)
			return nil
		}, agentv1.ResultStatus_RESULT_STATUS_OK},
		{"agent stopped while running", func(t *testing.T, e *outboxEnv, _ *fakeConn, stop func()) *Client {
			stop()
			waitOutbox(t, e.outbox, 1)
			return e.newAgent(t)
		}, agentv1.ResultStatus_RESULT_STATUS_CANCELED},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newOutboxEnv(t)
			run := func(client *Client) func() {
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				go func() { _ = client.Run(ctx); close(done) }()
				stop := func() { cancel(); <-done }
				t.Cleanup(stop)
				return stop
			}
			stop := run(e.newAgent(t))
			c := e.connect(t)
			e.startAction(t, c, "a1")

			if next := tt.disrupt(t, e, c, stop); next != nil {
				run(next)
			}
			c2 := e.connect(t)
			res := c2.expect(t, "stored result", func(m *agentv1.AgentMessage) bool { return m.GetActionResult() != nil }).GetActionResult()
			if res.GetActionId() != "a1" || res.GetStatus() != tt.wantStatus {
				t.Fatalf("result %v, want a1 with %v", res, tt.wantStatus)
			}
			waitOutbox(t, e.outbox, 0)
		})
	}
}

// TestResultsDroppedEvent checks that results dropped because the outbox was
// full are reported after the next Welcome.
func TestResultsDroppedEvent(t *testing.T) {
	e := newOutboxEnv(t)
	for i := range 17 { // limit is 16
		if err := e.outbox.Put(result(string(rune('a'+i)), 1)); err != nil {
			t.Fatal(err)
		}
	}
	client := e.newAgent(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = client.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	c := e.connect(t)
	var got []string
	ev := c.expect(t, "results_dropped", func(m *agentv1.AgentMessage) bool {
		if r := m.GetActionResult(); r != nil {
			got = append(got, r.GetActionId())
		}
		return m.GetEvent().GetKind() == "results_dropped"
	}).GetEvent()
	if ev.GetAttributes()["count"] != "1" || len(got) != 16 || got[0] != "b" {
		t.Fatalf("event %v, results %v", ev, got)
	}
}

func TestInspectOutbox(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, dir string)
		want  OutboxStats
	}{
		{"missing directory", func(*testing.T, string) {}, OutboxStats{}},
		{"results, temporary files and quarantine", func(t *testing.T, dir string) {
			write := func(name string, size int) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write("00000000000000000001-a.pb", 10)
			write("00000000000000000002-b.pb", 5)
			write(".tmp-00000000000000000003-c.pb", 100)
			write("notes.txt", 7)
			write("quarantine/00000000000000000000-x.pb", 3)
			write("quarantine/00000000000000000004-y.pb", 3)
		}, OutboxStats{Entries: 2, Bytes: 15, Quarantined: 2}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), OutboxDir)
			tt.setup(t, dir)
			got, err := InspectOutbox(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("InspectOutbox = %+v, want %+v", got, tt.want)
			}
			if tt.want == (OutboxStats{}) {
				if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("InspectOutbox created the directory")
				}
			}
		})
	}
}

type secretHandler struct {
	started chan struct{}
	release chan struct{}
	secret  string
	usePing bool
}

func (secretHandler) Capability() config.Capability          { return config.CapabilityNone }
func (secretHandler) Validate(*agentv1.ActionEnvelope) error { return nil }
func (h secretHandler) ContainsSecret(res *agentv1.ActionResult) bool {
	return h.usePing && res.GetPing().GetPayload() != ""
}
func (h secretHandler) Execute(ctx context.Context, _ *agentv1.ActionEnvelope, _ actions.ProgressFunc) (*agentv1.ActionResult, error) {
	close(h.started)
	select {
	case <-h.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if h.usePing {
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_Ping{Ping: &agentv1.PingResult{Payload: h.secret}}}, nil
	}
	return &agentv1.ActionResult{Result: &agentv1.ActionResult_KubernetesJoinToken{
		KubernetesJoinToken: &agentv1.KubernetesJoinToken{Token: h.secret},
	}}, nil
}

func TestSecretResultNeverPersistedToOutbox(t *testing.T) {
	const joinSecret = "K10deadbeef::server:NEVER_PERSIST_ME"
	ob, err := OpenOutbox(filepath.Join(t.TempDir(), OutboxDir), 10, 1<<20, quietLog)
	if err != nil {
		t.Fatal(err)
	}
	secretRes := &agentv1.ActionResult{
		ActionId: "tok-1",
		Status:   agentv1.ResultStatus_RESULT_STATUS_OK,
		Result: &agentv1.ActionResult_KubernetesJoinToken{
			KubernetesJoinToken: &agentv1.KubernetesJoinToken{Token: joinSecret},
		},
	}
	if err := ob.Put(secretRes); !errors.Is(err, ErrSecretResult) {
		t.Fatalf("Outbox.Put(secret) = %v, want ErrSecretResult", err)
	}
	if entries, err := ob.Entries(); err != nil || len(entries) != 0 {
		t.Fatalf("outbox entries = %v, err = %v", entries, err)
	}
	if got := ob.TakeDropped(); got != 0 {
		t.Fatalf("secret refusal incremented dropped counter: %d", got)
	}

	// Verify via Client.storeResult and session.requeueUnsent that neither
	// persists the secret or leaks it to logs.
	var logBuf strings.Builder
	log := slog.New(slog.NewTextHandler(&logBuf, nil))
	c := &Client{opts: Options{Outbox: ob}, log: log}
	c.storeResult(secretRes, false)
	s := &session{client: c, out: make(chan outboundMessage, 2)}
	s.out <- outboundMessage{
		msg: &agentv1.AgentMessage{Msg: &agentv1.AgentMessage_ActionResult{ActionResult: &agentv1.ActionResult{
			ActionId: "custom-secret",
			Status:   agentv1.ResultStatus_RESULT_STATUS_OK,
			Result:   &agentv1.ActionResult_Ping{Ping: &agentv1.PingResult{Payload: joinSecret}},
		}}},
		sensitive: true,
	}
	s.requeueUnsent()
	if entries, err := ob.Entries(); err != nil || len(entries) != 0 {
		t.Fatalf("outbox entries after secret drops = %v, err = %v", entries, err)
	}
	if strings.Contains(logBuf.String(), joinSecret) {
		t.Fatalf("log leaked secret: %s", logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "dropping secret action result") {
		t.Fatalf("expected drop warning log, got: %s", logBuf.String())
	}

	// Verify end-to-end: a handler returning a secret while disconnected drops
	// the result instead of storing it in the outbox.
	for _, tc := range []struct {
		name    string
		kind    string
		usePing bool
	}{
		{"kubernetes join token", "kubernetes", false},
		{"handler implementing ContainsSecret", "ping", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newOutboxEnv(t)
			sh := secretHandler{started: make(chan struct{}), release: make(chan struct{}), secret: joinSecret, usePing: tc.usePing}
			d := actions.NewDispatcher()
			d.Register(tc.kind, sh)
			nc, _ := nonce.Open("")
			ca := testpki.NewCA(t, "ca")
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

			stateDir := t.TempDir()
			store, _ := identity.NewStore(stateDir)
			key, _ := store.GenerateKey()
			_ = store.SaveCertificate(ca.Issue(t, key.Public(), "me", time.Now().Add(-time.Minute), 90*24*time.Hour))
			_ = store.SaveCABundle(ca.PEM())
			_ = store.SaveIdentity(identity.Identity{AgentID: "me", SigningKeys: []identity.SigningKey{{KeyID: "k1", PublicKey: e.signPriv.Public().(ed25519.PublicKey)}}})
			cfg := config.Default()
			cfg.Panel = config.Panel{EnrollURL: "https://127.0.0.1", AgentEndpoint: lis.Addr().String(), CAFingerprint: ca.Fingerprint()}
			var buf lockedBuffer
			client, err := New(Options{
				Config: cfg, Store: store, Dispatcher: d, Nonces: nc,
				Inventory: func(context.Context) *agentv1.Inventory { return &agentv1.Inventory{} },
				Logger:    slog.New(slog.NewTextHandler(&buf, nil)),
				Backoff:   &Backoff{Min: 10 * time.Millisecond, Max: 50 * time.Millisecond},
				Outbox:    ob,
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { _ = client.Run(ctx); close(done) }()
			t.Cleanup(func() { cancel(); <-done })

			conn := <-gw.conns
			conn.expect(t, "hello", func(m *agentv1.AgentMessage) bool { return m.GetHello() != nil })
			conn.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Welcome{Welcome: &agentv1.Welcome{
				AgentId: "me", PanelTime: timestamppb.Now(), HeartbeatIntervalSeconds: 60,
			}}}
			n := make([]byte, 16)
			_, _ = rand.Read(n)
			env := &agentv1.ActionEnvelope{
				ActionId: "sec-1", AgentId: "me", Nonce: n,
				IssuedAt: timestamppb.Now(), ExpiresAt: timestamppb.New(time.Now().Add(time.Minute)),
			}
			if tc.usePing {
				env.Action = &agentv1.ActionEnvelope_Ping{Ping: &agentv1.PingAction{}}
			} else {
				env.Action = &agentv1.ActionEnvelope_Kubernetes{Kubernetes: &agentv1.KubernetesAction{
					Op: &agentv1.KubernetesAction_ReadJoinToken{ReadJoinToken: &agentv1.KubernetesReadJoinToken{}},
				}}
			}
			sa, err := security.SignAction(e.signPriv, "k1", env)
			if err != nil {
				t.Fatal(err)
			}
			conn.out <- &agentv1.PanelMessage{Msg: &agentv1.PanelMessage_Action{Action: sa}}
			conn.expect(t, "ack", func(m *agentv1.AgentMessage) bool {
				return m.GetActionAck().GetStatus() == agentv1.AckStatus_ACK_STATUS_ACCEPTED
			})
			<-sh.started

			close(conn.done)
			next := <-gw.conns // hold reconnection before Welcome
			close(sh.release)
			deadline := time.Now().Add(5 * time.Second)
			for !strings.Contains(buf.String(), "dropping secret action result") {
				if time.Now().After(deadline) {
					t.Fatalf("expected secret result drop log, got: %s", buf.String())
				}
				time.Sleep(10 * time.Millisecond)
			}
			if entries, err := ob.Entries(); err != nil || len(entries) != 0 {
				t.Fatalf("secret result leaked to outbox: %v %v", entries, err)
			}
			if strings.Contains(buf.String(), joinSecret) {
				t.Fatalf("secret leaked to logs: %s", buf.String())
			}
			gw.conns <- next
			cancel()
			<-done
		})
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type fakeControlClient struct {
	grpc.ClientStream
	sent []*agentv1.AgentMessage
}

func (f *fakeControlClient) Send(m *agentv1.AgentMessage) error {
	f.sent = append(f.sent, m)
	return nil
}

func (f *fakeControlClient) Recv() (*agentv1.PanelMessage, error) {
	return nil, io.EOF
}

func TestFlushOutboxDoesNotDeadlockWithFullQueue(t *testing.T) {
	ob, err := OpenOutbox(filepath.Join(t.TempDir(), OutboxDir), 2, 1<<20, quietLog)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"r1", "r2", "r3"} { // drops r1 -> dropped == 1
		if err := ob.Put(result(id, 1)); err != nil {
			t.Fatal(err)
		}
	}
	stream := &fakeControlClient{}
	s := &session{
		client: &Client{opts: Options{Outbox: ob}, log: quietLog, clock: &Clock{}},
		stream: stream,
		ctx:    context.Background(),
		out:    make(chan outboundMessage, 64),
	}
	// Fill s.out completely before writeLoop starts.
	for range cap(s.out) {
		s.out <- outboundMessage{msg: &agentv1.AgentMessage{}}
	}
	done := make(chan error, 1)
	go func() { done <- s.flushOutbox() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("flushOutbox failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("flushOutbox deadlocked with a full send channel")
	}
	if len(stream.sent) != 3 {
		t.Fatalf("sent %d messages, want 3 (2 results + results_dropped)", len(stream.sent))
	}
	if stream.sent[0].GetActionResult().GetActionId() != "r2" ||
		stream.sent[1].GetActionResult().GetActionId() != "r3" ||
		stream.sent[2].GetEvent().GetKind() != "results_dropped" {
		t.Fatalf("unexpected flush order: %v", stream.sent)
	}
}
