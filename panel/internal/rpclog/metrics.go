package rpclog

import (
	"context"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
)

// Procedures returns the Connect procedure names ("/package.Service/Method")
// of all methods of the given services: the allowed values of the procedure
// label of Metrics.
func Procedures(services ...protoreflect.ServiceDescriptor) []string {
	var out []string
	for _, s := range services {
		methods := s.Methods()
		for i := range methods.Len() {
			out = append(out, "/"+string(s.FullName())+"/"+string(methods.Get(i).Name()))
		}
	}
	return out
}

// Metrics returns an interceptor that counts every RPC and stream in
// zenitdeck_rpc_requests_total{procedure,code} and observes its duration in
// zenitdeck_rpc_duration_seconds{procedure}. Procedures outside the given list
// are recorded as telemetry.ProcedureOther, so the label set stays bounded.
// Place it outermost (next to Interceptor) so that it also counts denials.
func Metrics(tm *telemetry.Metrics, procedures []string) connect.Interceptor {
	known := make(map[string]bool, len(procedures))
	for _, p := range procedures {
		known[p] = true
	}
	return &metricsInterceptor{tm: tm, known: known}
}

type metricsInterceptor struct {
	tm    *telemetry.Metrics
	known map[string]bool
}

func (m *metricsInterceptor) observe(procedure string, start time.Time, err error) {
	if !m.known[procedure] {
		procedure = telemetry.ProcedureOther
	}
	code := "ok"
	if err != nil {
		code = connect.CodeOf(err).String()
	}
	m.tm.RPCRequests.WithLabelValues(procedure, code).Inc()
	m.tm.RPCDuration.WithLabelValues(procedure).Observe(time.Since(start).Seconds())
}

func (m *metricsInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if req.Spec().IsClient {
			return next(ctx, req)
		}
		start := time.Now()
		res, err := next(ctx, req)
		m.observe(req.Spec().Procedure, start, err)
		return res, err
	}
}

func (m *metricsInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (m *metricsInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		start := time.Now()
		err := next(ctx, conn)
		m.observe(conn.Spec().Procedure, start, err)
		return err
	}
}
