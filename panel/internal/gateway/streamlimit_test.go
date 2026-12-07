package gateway

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

type fakeServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (f fakeServerStream) Context() context.Context { return f.ctx }

func streamFrom(port int) grpc.ServerStream {
	ctx := peer.NewContext(context.Background(), &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: port}})
	return fakeServerStream{ctx: ctx}
}

func TestStreamLimiter(t *testing.T) {
	agentMethod := agentServicePrefix + "Control"
	tests := []struct {
		name   string
		method string
		// open streams already held on the connection
		held int
		want codes.Code
	}{
		{"agent stream below limit", agentMethod, 1, codes.OK},
		{"agent stream at limit", agentMethod, 2, codes.ResourceExhausted},
		{"other service not counted", "/zenitdeck.clusteragent.v1.ClusterAgentGatewayService/Tunnel", 2, codes.OK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := newStreamLimiter(2)
			ss := streamFrom(40000)
			p, _ := peer.FromContext(ss.Context())
			for range tt.held {
				if _, ok := l.acquire(p.Addr.String()); !ok {
					t.Fatal("setup: acquire failed")
				}
			}
			called := false
			err := l.intercept(nil, ss, &grpc.StreamServerInfo{FullMethod: tt.method}, func(any, grpc.ServerStream) error {
				called = true
				return nil
			})
			if got := status.Code(err); got != tt.want {
				t.Fatalf("code = %v, want %v", got, tt.want)
			}
			if called != (tt.want == codes.OK) {
				t.Fatalf("handler called = %v", called)
			}
		})
	}
}

func TestStreamLimiterRelease(t *testing.T) {
	l := newStreamLimiter(1)
	release, ok := l.acquire("a")
	if !ok {
		t.Fatal("first acquire refused")
	}
	if _, ok := l.acquire("a"); ok {
		t.Fatal("second acquire on the same connection allowed")
	}
	if _, ok := l.acquire("b"); !ok {
		t.Fatal("acquire on another connection refused")
	}
	release()
	if _, ok := l.acquire("a"); !ok {
		t.Fatal("acquire after release refused")
	}
	if len(l.open) != 2 {
		t.Fatalf("open = %v", l.open)
	}
}
