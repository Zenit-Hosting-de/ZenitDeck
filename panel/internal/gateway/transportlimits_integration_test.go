package gateway

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// TestTransportMessageLimits sends a message beyond agent.max_message_bytes
// and a header list beyond agent.max_header_list_bytes: both are refused,
// and a regular connection still works on the same listener.
func TestTransportMessageLimits(t *testing.T) {
	pool := startDB(t)
	q := sqlc.New(pool)
	ca := testCA(t)
	env := startLimitedGateway(t, pool, ca, Options{MaxMessageBytes: 64 << 10, MaxHeaderListBytes: 8 << 10})
	a := newTestAgent(t, ca, pki.KindNode)
	a.register(t, q, a.id, pki.KindNode)
	client := agentv1.NewAgentGatewayServiceClient(env.dial(t, a))
	recvCode := func(ctx context.Context, msg *agentv1.AgentMessage) codes.Code {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		stream, err := client.Control(ctx)
		if err == nil {
			err = stream.Send(msg)
			if err == nil || errors.Is(err, io.EOF) {
				_, err = stream.Recv()
			}
		}
		return status.Code(err)
	}

	big := helloMsg(&agentv1.Hello{AgentVersion: strings.Repeat("v", 100<<10)})
	if code := recvCode(t.Context(), big); code != codes.ResourceExhausted {
		t.Fatalf("oversized message: %v, want ResourceExhausted", code)
	}
	hdr := metadata.AppendToOutgoingContext(t.Context(), "x-pad", strings.Repeat("h", 16<<10))
	if code := recvCode(hdr, helloMsg(&agentv1.Hello{})); code == codes.OK || code == codes.DeadlineExceeded {
		t.Fatalf("oversized header list: %v, want it refused", code)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := client.Control(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hello(t, stream, &agentv1.Hello{})
	go answerPings(stream)
	pctx, pcancel := context.WithTimeout(ctx, 5*time.Second)
	defer pcancel()
	if err := ping(pctx, env.g, a.id); err != nil {
		t.Fatalf("regular stream after the refusals: %v", err)
	}
}
