package gateway

import (
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// agentServicePrefix is the method prefix of the node agent service.
var agentServicePrefix = "/" + agentv1.AgentGatewayService_ServiceDesc.ServiceName + "/"

// streamLimiter bounds the concurrent AgentGatewayService streams of one
// connection when the transport allows more streams than
// MaxStreamsPerConnection (Options.TransportMaxStreams: cluster agent
// tunnels share the listener). Streams of other services are not counted.
type streamLimiter struct {
	max  int
	mu   sync.Mutex
	open map[string]int
}

func newStreamLimiter(limit uint32) *streamLimiter {
	return &streamLimiter{max: int(limit), open: map[string]int{}}
}

// acquire reserves a stream slot of the connection key; ok is false when the
// connection already has max streams.
func (l *streamLimiter) acquire(key string) (release func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open[key] >= l.max {
		return nil, false
	}
	l.open[key]++
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.open[key]--; l.open[key] <= 0 {
			delete(l.open, key)
		}
	}, true
}

// intercept is the grpc.StreamServerInterceptor of the limiter.
func (l *streamLimiter) intercept(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	if !strings.HasPrefix(info.FullMethod, agentServicePrefix) {
		return handler(srv, ss)
	}
	key := ""
	if p, ok := peer.FromContext(ss.Context()); ok && p.Addr != nil {
		// The remote address identifies the TCP connection while it is open.
		key = p.Addr.String()
	}
	release, ok := l.acquire(key)
	if !ok {
		return status.Error(codes.ResourceExhausted, "too many streams on this connection")
	}
	defer release()
	return handler(srv, ss)
}
