package terminal

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/streams"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

type plainSigner struct{}

func (plainSigner) Sign(env *agentv1.ActionEnvelope) (*agentv1.SignedAction, error) {
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(env)
	return &agentv1.SignedAction{Payload: b, KeyId: "test"}, err
}

func TestBrokerOpenerSendsSignedTerminalOpen(t *testing.T) {
	var (
		mu   sync.Mutex
		sent *agentv1.PanelMessage
	)
	cfg := streams.DefaultConfig()
	b, err := streams.NewBroker(streams.Options{Config: cfg, Send: func(_ uuid.UUID, m *agentv1.PanelMessage) bool {
		mu.Lock()
		sent = m
		mu.Unlock()
		return true
	}})
	if err != nil {
		t.Fatal(err)
	}
	o := &BrokerOpener{Broker: b, Signer: plainSigner{}, TTL: 30 * time.Second}
	server, user, sess := uuid.New(), uuid.New(), uuid.New()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	// No agent answers: Open gives up with the context.
	_, err = o.Open(ctx, OpenParams{ServerID: server, UserID: user, Username: "alice", SessionID: sess, Cols: 120, Rows: 40, LoginUser: "deploy", Term: "xterm-256color"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	os := sent.GetOpenStream()
	if os == nil || os.GetPurpose() != agentv1.StreamPurpose_STREAM_PURPOSE_TERMINAL || len(os.GetStreamId()) != 32 {
		t.Fatalf("open stream = %v", sent)
	}
	var env agentv1.ActionEnvelope
	if err := proto.Unmarshal(os.GetAuthorization().GetPayload(), &env); err != nil {
		t.Fatal(err)
	}
	to := env.GetTerminalOpen()
	if env.GetAgentId() != server.String() || env.GetRequestedBy() != "alice" || env.GetAuditId() != "terminal_session:"+sess.String() ||
		to.GetCols() != 120 || to.GetRows() != 40 || to.GetLoginUser() != "deploy" || to.GetEnv()["TERM"] != "xterm-256color" {
		t.Fatalf("envelope = %v", &env)
	}
	if ttl := env.GetExpiresAt().AsTime().Sub(env.GetIssuedAt().AsTime()); ttl != 30*time.Second {
		t.Fatalf("ttl = %v", ttl)
	}
	if p, a := b.Counts(); p != 0 || a != 0 {
		t.Fatalf("broker not cleaned up: %d %d", p, a)
	}
}
