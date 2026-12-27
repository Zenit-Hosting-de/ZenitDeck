package serviceunits

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/keystore"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/streams"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"
)

// ---------------------------------------------------------------------------
// fakes

type fakeGateway struct {
	mu        sync.Mutex
	caps      map[uuid.UUID]*agentv1.Capabilities
	result    *agentv1.ActionResult
	err       error
	envelopes []*agentv1.ActionEnvelope
	requests  []gateway.Request
}

func (g *fakeGateway) Capabilities(id uuid.UUID) (*agentv1.Capabilities, bool) {
	c, ok := g.caps[id]
	return c, ok
}

func (g *fakeGateway) Execute(_ context.Context, r gateway.Request) (*agentv1.ActionResult, error) {
	env := &agentv1.ActionEnvelope{AgentId: r.AgentID.String(), RequestedBy: r.RequestedBy, AuditId: r.AuditID}
	r.Set(env)
	g.mu.Lock()
	g.envelopes = append(g.envelopes, env)
	g.requests = append(g.requests, r)
	g.mu.Unlock()
	return g.result, g.err
}

func (g *fakeGateway) calls() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.envelopes)
}

type fakeAuditor struct {
	mu      sync.Mutex
	entries []audit.Entry
	err     error
}

func (a *fakeAuditor) Write(_ context.Context, e audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
	return a.err
}

func (a *fakeAuditor) all() []audit.Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]audit.Entry(nil), a.entries...)
}

type fakeStream struct {
	frames []*agentv1.StreamFrame
	end    error // returned after all frames; nil blocks until Close
	mu     sync.Mutex
	closed chan struct{}
	once   sync.Once
}

func newFakeStream(end error, frames ...*agentv1.StreamFrame) *fakeStream {
	return &fakeStream{frames: frames, end: end, closed: make(chan struct{})}
}

func (s *fakeStream) Recv() (*agentv1.StreamFrame, error) {
	s.mu.Lock()
	if len(s.frames) > 0 {
		f := s.frames[0]
		s.frames = s.frames[1:]
		s.mu.Unlock()
		return f, nil
	}
	s.mu.Unlock()
	if s.end != nil {
		return nil, s.end
	}
	<-s.closed
	return nil, streams.ErrClosed
}

func (s *fakeStream) Close() { s.once.Do(func() { close(s.closed) }) }

func (s *fakeStream) isClosed() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

type fakeOpener struct {
	mu     sync.Mutex
	stream *fakeStream
	err    error
	reqs   []streams.OpenRequest
}

func (o *fakeOpener) Open(_ context.Context, r streams.OpenRequest) (FrameStream, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.reqs = append(o.reqs, r)
	if o.err != nil {
		return nil, o.err
	}
	return o.stream, nil
}

// ---------------------------------------------------------------------------
// harness

var (
	serverOnline   = uuid.MustParse("11111111-1111-4111-8111-111111111111")
	serverNoCap    = uuid.MustParse("22222222-2222-4222-8222-222222222222")
	serverOffline  = uuid.MustParse("33333333-3333-4333-8333-333333333333")
	testPrincipal  = auth.Principal{UserID: uuid.MustParse("44444444-4444-4444-8444-444444444444"), Username: "alice", Role: auth.RoleOperator, MFA: true}
	testSigner     *keystore.Signer
	testVerifier   *security.Verifier
	errFromGateway = errors.New("boom")
)

func init() {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	testSigner = keystore.NewSigner(priv)
	testVerifier, err = security.NewVerifier(testSigner.PublicKeys())
	if err != nil {
		panic(err)
	}
}

type env struct {
	gw     *fakeGateway
	opener *fakeOpener
	audit  *fakeAuditor
	h      *Handler
	client apiv1connect.ServiceUnitServiceClient
}

// principalInterceptor stands in for the auth interceptor.
type principalInterceptor struct{}

func (principalInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, r connect.AnyRequest) (connect.AnyResponse, error) {
		return next(auth.WithPrincipal(ctx, testPrincipal), r)
	}
}

func (principalInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (principalInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, c connect.StreamingHandlerConn) error {
		return next(auth.WithPrincipal(ctx, testPrincipal), c)
	}
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{
		gw: &fakeGateway{caps: map[uuid.UUID]*agentv1.Capabilities{
			serverOnline: {Services: true},
			serverNoCap:  {Services: false},
		}, result: &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK}},
		opener: &fakeOpener{},
		audit:  &fakeAuditor{},
	}
	h, err := NewHandler(e.gw, e.opener, testSigner, e.audit, nil, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	e.h = h
	mux := http.NewServeMux()
	path, handler := apiv1connect.NewServiceUnitServiceHandler(h, connect.WithInterceptors(principalInterceptor{}))
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	e.client = apiv1connect.NewServiceUnitServiceClient(srv.Client(), srv.URL)
	return e
}

func ok(r proto.Message) *agentv1.ActionResult {
	res := &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_OK}
	switch v := r.(type) {
	case *agentv1.UnitList:
		res.Result = &agentv1.ActionResult_Units{Units: v}
	case *agentv1.Unit:
		res.Result = &agentv1.ActionResult_Unit{Unit: v}
	case *agentv1.JournalEntries:
		res.Result = &agentv1.ActionResult_Journal{Journal: v}
	}
	return res
}

func failed(msg string) *agentv1.ActionResult {
	return &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_ERROR, Error: msg}
}

func codeOf(err error) connect.Code {
	if err == nil {
		return 0
	}
	return connect.CodeOf(err)
}

func u32(v uint32) *uint32 { return &v }

// ---------------------------------------------------------------------------

func TestListUnits(t *testing.T) {
	units := &agentv1.UnitList{Units: []*agentv1.Unit{{Name: "nginx.service", ActiveState: "active"}}}
	tests := []struct {
		name      string
		req       *apiv1.ListUnitsRequest
		result    *agentv1.ActionResult
		gwErr     error
		wantCode  connect.Code
		wantCalls int
	}{
		{name: "ok", req: &apiv1.ListUnitsRequest{ServerId: serverOnline.String(), Patterns: []string{"nginx*.service"}, States: []string{"active"}}, result: ok(units), wantCalls: 1},
		{name: "bad server id", req: &apiv1.ListUnitsRequest{ServerId: "nope"}, wantCode: connect.CodeInvalidArgument},
		{name: "nil server id", req: &apiv1.ListUnitsRequest{ServerId: uuid.Nil.String()}, wantCode: connect.CodeInvalidArgument},
		{name: "bad pattern", req: &apiv1.ListUnitsRequest{ServerId: serverOnline.String(), Patterns: []string{"-x;rm"}}, wantCode: connect.CodeInvalidArgument},
		{name: "too many patterns", req: &apiv1.ListUnitsRequest{ServerId: serverOnline.String(), Patterns: make([]string, 33)}, wantCode: connect.CodeInvalidArgument},
		{name: "bad state", req: &apiv1.ListUnitsRequest{ServerId: serverOnline.String(), States: []string{"Active"}}, wantCode: connect.CodeInvalidArgument},
		{name: "offline", req: &apiv1.ListUnitsRequest{ServerId: serverOffline.String()}, wantCode: connect.CodeUnavailable},
		{name: "capability disabled", req: &apiv1.ListUnitsRequest{ServerId: serverNoCap.String()}, wantCode: connect.CodeFailedPrecondition},
		{name: "disconnected during call", req: &apiv1.ListUnitsRequest{ServerId: serverOnline.String()}, gwErr: gateway.ErrNotConnected, wantCode: connect.CodeUnavailable, wantCalls: 1},
		{name: "policy rejection", req: &apiv1.ListUnitsRequest{ServerId: serverOnline.String()}, gwErr: fmt.Errorf("%w: %s", gateway.ErrRejected, "denied by local policy: capability \"services\" disabled"), wantCode: connect.CodeFailedPrecondition, wantCalls: 1},
		{name: "invalid param rejection", req: &apiv1.ListUnitsRequest{ServerId: serverOnline.String()}, gwErr: fmt.Errorf("%w: %s", gateway.ErrRejected, "invalid parameters: bad"), wantCode: connect.CodeInvalidArgument, wantCalls: 1},
		{name: "unsupported rejection", req: &apiv1.ListUnitsRequest{ServerId: serverOnline.String()}, gwErr: fmt.Errorf("%w: %s", gateway.ErrRejected, "unsupported action: \"service\""), wantCode: connect.CodeUnimplemented, wantCalls: 1},
		{name: "timeout", req: &apiv1.ListUnitsRequest{ServerId: serverOnline.String()}, gwErr: context.DeadlineExceeded, wantCode: connect.CodeDeadlineExceeded, wantCalls: 1},
		{name: "other gateway error", req: &apiv1.ListUnitsRequest{ServerId: serverOnline.String()}, gwErr: errFromGateway, wantCode: connect.CodeInternal, wantCalls: 1},
		{name: "agent error", req: &apiv1.ListUnitsRequest{ServerId: serverOnline.String()}, result: failed("list units: dbus down"), wantCode: connect.CodeUnknown, wantCalls: 1},
		{name: "no systemd on the server", req: &apiv1.ListUnitsRequest{ServerId: serverOnline.String()}, result: failed("list units: connect to systemd: dial unix /run/systemd/private: no such file or directory"), wantCode: connect.CodeFailedPrecondition, wantCalls: 1},
		{name: "wrong result type", req: &apiv1.ListUnitsRequest{ServerId: serverOnline.String()}, result: ok(&agentv1.Unit{}), wantCode: connect.CodeInternal, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.gw.result, e.gw.err = tt.result, tt.gwErr
			resp, err := e.client.ListUnits(context.Background(), connect.NewRequest(tt.req))
			if codeOf(err) != tt.wantCode {
				t.Fatalf("err = %v, want code %v", err, tt.wantCode)
			}
			if e.gw.calls() != tt.wantCalls {
				t.Fatalf("gateway calls = %d, want %d", e.gw.calls(), tt.wantCalls)
			}
			if err != nil {
				return
			}
			if len(resp.Msg.GetUnits()) != 1 || resp.Msg.GetUnits()[0].GetName() != "nginx.service" {
				t.Fatalf("units = %v", resp.Msg.GetUnits())
			}
			list := e.gw.envelopes[0].GetService().GetList()
			if list.GetPatterns()[0] != "nginx*.service" || list.GetStates()[0] != "active" {
				t.Fatalf("action = %v", list)
			}
			if e.gw.requests[0].RequestedBy != "alice" || e.gw.requests[0].AgentID != serverOnline {
				t.Fatalf("request = %+v", e.gw.requests[0])
			}
			if len(e.audit.all()) != 0 {
				t.Fatal("read-only call audited")
			}
		})
	}
}

func TestGetUnit(t *testing.T) {
	tests := []struct {
		name     string
		unit     string
		result   *agentv1.ActionResult
		wantCode connect.Code
	}{
		{name: "ok", unit: "nginx.service", result: ok(&agentv1.Unit{Name: "nginx.service"})},
		{name: "template instance", unit: "getty@tty1.service", result: ok(&agentv1.Unit{Name: "getty@tty1.service"})},
		{name: "empty", unit: "", wantCode: connect.CodeInvalidArgument},
		{name: "option injection", unit: "--now.service", wantCode: connect.CodeInvalidArgument},
		{name: "path traversal", unit: "../x.service", wantCode: connect.CodeInvalidArgument},
		{name: "wrong type", unit: "sda.device", wantCode: connect.CodeInvalidArgument},
		{name: "shell chars", unit: "a;b.service", wantCode: connect.CodeInvalidArgument},
		{name: "too long", unit: strings.Repeat("a", 250) + ".service", wantCode: connect.CodeInvalidArgument},
		{name: "not found on agent", unit: "missing.service", result: failed("unit missing.service not found"), wantCode: connect.CodeNotFound},
		{name: "wrong result type", unit: "nginx.service", result: ok(&agentv1.UnitList{}), wantCode: connect.CodeInternal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.gw.result = tt.result
			resp, err := e.client.GetUnit(context.Background(), connect.NewRequest(&apiv1.GetUnitRequest{ServerId: serverOnline.String(), Unit: tt.unit}))
			if codeOf(err) != tt.wantCode {
				t.Fatalf("err = %v, want %v", err, tt.wantCode)
			}
			if err != nil {
				return
			}
			if resp.Msg.GetUnit().GetName() != tt.unit || e.gw.envelopes[0].GetService().GetStatus().GetUnit() != tt.unit {
				t.Fatalf("resp = %v, env = %v", resp.Msg, e.gw.envelopes[0])
			}
		})
	}
}

func TestControlUnit(t *testing.T) {
	after := &agentv1.Unit{Name: "nginx.service", ActiveState: "active", UnitFileState: "enabled"}
	tests := []struct {
		name       string
		server     uuid.UUID
		unit       string
		op         agentv1.UnitOperation
		result     *agentv1.ActionResult
		gwErr      error
		auditErr   error
		wantCode   connect.Code
		wantAudit  string // "" = no audit entry
		wantCalls  int
		wantErrMsg string
	}{
		{name: "restart ok", server: serverOnline, unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_RESTART, result: ok(after), wantAudit: audit.ResultOK, wantCalls: 1},
		{name: "audit failure fails closed", server: serverOnline, unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_ENABLE, result: ok(after), auditErr: errors.New("db down"), wantCode: connect.CodeInternal, wantAudit: audit.ResultOK, wantCalls: 1},
		{name: "audit failure on error fails closed", server: serverOffline, unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_STOP, auditErr: errors.New("db down"), wantCode: connect.CodeInternal, wantAudit: audit.ResultError},
		{name: "invalid unit not audited", server: serverOnline, unit: "x", op: agentv1.UnitOperation_UNIT_OPERATION_START, wantCode: connect.CodeInvalidArgument},
		{name: "missing op", server: serverOnline, unit: "nginx.service", wantCode: connect.CodeInvalidArgument},
		{name: "unknown op", server: serverOnline, unit: "nginx.service", op: agentv1.UnitOperation(99), wantCode: connect.CodeInvalidArgument},
		{name: "offline audited", server: serverOffline, unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_STOP, wantCode: connect.CodeUnavailable, wantAudit: audit.ResultError},
		{name: "capability disabled audited", server: serverNoCap, unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_STOP, wantCode: connect.CodeFailedPrecondition, wantAudit: audit.ResultError},
		{name: "protected unit", server: serverOnline, unit: "zenitdeck-agent.service", op: agentv1.UnitOperation_UNIT_OPERATION_STOP,
			result: failed("stop zenitdeck-agent.service: unit is protected by the local agent configuration"), wantCode: connect.CodeFailedPrecondition, wantAudit: audit.ResultError, wantCalls: 1},
		{name: "job failed", server: serverOnline, unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_START,
			result: failed("nginx.service: systemd job did not complete (result \"failed\")"), wantCode: connect.CodeAborted, wantAudit: audit.ResultError, wantCalls: 1, wantErrMsg: "job did not complete"},
		{name: "rejected by policy", server: serverOnline, unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_START,
			gwErr: fmt.Errorf("%w: %s", gateway.ErrRejected, "denied by local policy"), wantCode: connect.CodeFailedPrecondition, wantAudit: audit.ResultError, wantCalls: 1},
		{name: "disconnected", server: serverOnline, unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_START,
			gwErr: gateway.ErrDisconnected, wantCode: connect.CodeUnavailable, wantAudit: audit.ResultError, wantCalls: 1},
		{name: "canceled on agent", server: serverOnline, unit: "nginx.service", op: agentv1.UnitOperation_UNIT_OPERATION_START,
			result: &agentv1.ActionResult{Status: agentv1.ResultStatus_RESULT_STATUS_CANCELED}, wantCode: connect.CodeCanceled, wantAudit: audit.ResultError, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.gw.result, e.gw.err, e.audit.err = tt.result, tt.gwErr, tt.auditErr
			met := telemetry.New()
			e.h.SetMetrics(met)
			resp, err := e.client.ControlUnit(context.Background(), connect.NewRequest(&apiv1.ControlUnitRequest{
				ServerId: tt.server.String(), Unit: tt.unit, Op: tt.op,
			}))
			if codeOf(err) != tt.wantCode {
				t.Fatalf("err = %v, want %v", err, tt.wantCode)
			}
			if tt.wantErrMsg != "" && !strings.Contains(err.Error(), tt.wantErrMsg) {
				t.Fatalf("err = %v, want message containing %q", err, tt.wantErrMsg)
			}
			if e.gw.calls() != tt.wantCalls {
				t.Fatalf("calls = %d, want %d", e.gw.calls(), tt.wantCalls)
			}
			entries := e.audit.all()
			if tt.wantAudit == "" {
				if len(entries) != 0 {
					t.Fatalf("unexpected audit entries %v", entries)
				}
			} else {
				if len(entries) != 1 {
					t.Fatalf("audit entries = %d", len(entries))
				}
				a := entries[0]
				if a.Action != ActionControl || a.Result != tt.wantAudit || a.Actor != "alice" || !a.ActorUserID.Valid ||
					a.TargetKind != "server" || a.TargetID != tt.server.String() || a.Details["unit"] != tt.unit || a.Details["op"] != opName(tt.op) {
					t.Fatalf("audit entry %+v", a)
				}
				if tt.wantAudit == audit.ResultError && a.Error == "" {
					t.Fatal("audit error message missing")
				}
				if tt.wantCalls > 0 && e.gw.requests[0].AuditID != a.Details["audit_id"] {
					t.Fatalf("audit id not passed to the agent: %q vs %v", e.gw.requests[0].AuditID, a.Details["audit_id"])
				}
			}
			// Only validated operations are counted (op label bounded); the
			// metric tracks the agent action outcome even if audit persistence
			// subsequently fails closed.
			if tt.wantAudit != "" {
				okCnt, failedCnt := testutil.ToFloat64(met.ServiceControl.WithLabelValues(opName(tt.op), telemetry.ResultOK)),
					testutil.ToFloat64(met.ServiceControl.WithLabelValues(opName(tt.op), telemetry.ResultError))
				if (tt.wantAudit == audit.ResultOK && (okCnt != 1 || failedCnt != 0)) || (tt.wantAudit == audit.ResultError && (okCnt != 0 || failedCnt != 1)) {
					t.Fatalf("service_control_total ok=%v error=%v (wantAudit %s, err %v)", okCnt, failedCnt, tt.wantAudit, err)
				}
			}
			if err == nil {
				if resp.Msg.GetUnit().GetActiveState() != "active" {
					t.Fatalf("resp %v", resp.Msg)
				}
				c := e.gw.envelopes[0].GetService().GetControl()
				if c.GetUnit() != tt.unit || c.GetOp() != tt.op {
					t.Fatalf("action %v", c)
				}
			}
		})
	}
}

func TestQueryJournal(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	entries := &agentv1.JournalEntries{Entries: []*agentv1.JournalEntry{{Message: "hello", Cursor: "s=1"}}, NextCursor: "s=1", Truncated: true}
	tests := []struct {
		name      string
		server    uuid.UUID
		req       *apiv1.QueryJournalRequest
		result    *agentv1.ActionResult
		gwErr     error
		auditErr  error
		wantCode  connect.Code
		wantLimit uint32
		wantAudit string // "" = no audit entry (request rejected before)
		wantCalls int
	}{
		{name: "defaults", req: &apiv1.QueryJournalRequest{}, result: ok(entries), wantLimit: 500, wantAudit: audit.ResultOK, wantCalls: 1},
		{name: "all filters", req: &apiv1.QueryJournalRequest{Unit: "nginx.service", Since: timestamppb.New(now.Add(-time.Hour)), Until: timestamppb.New(now),
			Limit: 100, MaxPriority: u32(3), Grep: "error 500", Cursor: "s=abc;i=1f;b=x_y", BootCurrent: true}, result: ok(entries), wantLimit: 100,
			wantAudit: audit.ResultOK, wantCalls: 1},
		{name: "max limit", req: &apiv1.QueryJournalRequest{Limit: 5000}, result: ok(entries), wantLimit: 5000, wantAudit: audit.ResultOK, wantCalls: 1},
		{name: "limit too high", req: &apiv1.QueryJournalRequest{Limit: 5001}, wantCode: connect.CodeInvalidArgument},
		{name: "bad unit", req: &apiv1.QueryJournalRequest{Unit: "-x.service"}, wantCode: connect.CodeInvalidArgument},
		{name: "priority out of range", req: &apiv1.QueryJournalRequest{MaxPriority: u32(8)}, wantCode: connect.CodeInvalidArgument},
		{name: "grep too long", req: &apiv1.QueryJournalRequest{Grep: strings.Repeat("a", 257)}, wantCode: connect.CodeInvalidArgument},
		{name: "grep control char", req: &apiv1.QueryJournalRequest{Grep: "a\nb"}, wantCode: connect.CodeInvalidArgument},
		{name: "bad cursor", req: &apiv1.QueryJournalRequest{Cursor: "s=1 --since"}, wantCode: connect.CodeInvalidArgument},
		{name: "until before since", req: &apiv1.QueryJournalRequest{Since: timestamppb.New(now), Until: timestamppb.New(now.Add(-time.Second))}, wantCode: connect.CodeInvalidArgument},
		{name: "invalid timestamp", req: &apiv1.QueryJournalRequest{Since: &timestamppb.Timestamp{Seconds: 1, Nanos: -1}}, wantCode: connect.CodeInvalidArgument},
		{name: "wrong result type", req: &apiv1.QueryJournalRequest{}, result: ok(&agentv1.Unit{}), wantCode: connect.CodeInternal,
			wantAudit: audit.ResultError, wantCalls: 1},
		{name: "agent error audited", req: &apiv1.QueryJournalRequest{Grep: "password"}, result: failed("journalctl: invalid argument"),
			wantCode: connect.CodeInvalidArgument, wantAudit: audit.ResultError, wantCalls: 1},
		{name: "gateway error audited", req: &apiv1.QueryJournalRequest{}, gwErr: gateway.ErrDisconnected,
			wantCode: connect.CodeUnavailable, wantAudit: audit.ResultError, wantCalls: 1},
		{name: "capability denied audited", server: serverNoCap, req: &apiv1.QueryJournalRequest{Unit: "nginx.service"},
			wantCode: connect.CodeFailedPrecondition, wantAudit: audit.ResultError},
		{name: "offline audited", server: serverOffline, req: &apiv1.QueryJournalRequest{}, wantCode: connect.CodeUnavailable, wantAudit: audit.ResultError},
		{name: "no entries without audit record", req: &apiv1.QueryJournalRequest{}, result: ok(entries), auditErr: errors.New("db down"),
			wantCode: connect.CodeInternal, wantAudit: audit.ResultOK, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.gw.result, e.gw.err, e.audit.err = tt.result, tt.gwErr, tt.auditErr
			server := tt.server
			if server == uuid.Nil {
				server = serverOnline
			}
			tt.req.ServerId = server.String()
			resp, err := e.client.QueryJournal(context.Background(), connect.NewRequest(tt.req))
			if codeOf(err) != tt.wantCode {
				t.Fatalf("err = %v, want %v", err, tt.wantCode)
			}
			if e.gw.calls() != tt.wantCalls {
				t.Fatalf("calls = %d, want %d", e.gw.calls(), tt.wantCalls)
			}
			entries := e.audit.all()
			if tt.wantAudit == "" {
				if len(entries) != 0 {
					t.Fatalf("unexpected audit entries %v", entries)
				}
			} else {
				if len(entries) != 1 {
					t.Fatalf("audit entries = %d", len(entries))
				}
				a := entries[0]
				if a.Action != ActionQuery || a.Result != tt.wantAudit || a.Actor != "alice" || a.TargetKind != "server" ||
					a.TargetID != server.String() || a.Details["unit"] != tt.req.GetUnit() || a.Details["audit_id"] == "" {
					t.Fatalf("audit entry %+v", a)
				}
				if tt.wantAudit == audit.ResultError && a.Error == "" {
					t.Fatal("audit error message missing")
				}
				if g := tt.req.GetGrep(); g != "" && a.Details["grep"] != g {
					t.Fatalf("grep not audited: %v", a.Details)
				}
				if tt.req.MaxPriority != nil && a.Details["max_priority"] != tt.req.GetMaxPriority() {
					t.Fatalf("max_priority not audited: %v", a.Details)
				}
				if tt.req.Since != nil && (a.Details["since"] == nil || a.Details["until"] == nil) {
					t.Fatalf("range not audited: %v", a.Details)
				}
				if tt.wantCalls > 0 {
					if e.gw.requests[0].AuditID != a.Details["audit_id"] || e.gw.envelopes[0].GetAuditId() != a.Details["audit_id"] {
						t.Fatalf("audit id not passed to the agent: %q vs %v", e.gw.requests[0].AuditID, a.Details["audit_id"])
					}
				}
			}
			if err != nil {
				return
			}
			q := e.gw.envelopes[0].GetJournal()
			if q.GetLimit() != tt.wantLimit || q.GetUnit() != tt.req.GetUnit() || q.GetGrep() != tt.req.GetGrep() ||
				q.GetCursor() != tt.req.GetCursor() || q.GetBootCurrent() != tt.req.GetBootCurrent() ||
				(tt.req.MaxPriority != nil && q.GetMaxPriority() != tt.req.GetMaxPriority()) || (tt.req.MaxPriority == nil && q.MaxPriority != nil) {
				t.Fatalf("query = %v", q)
			}
			if !proto.Equal(q.GetSince(), tt.req.GetSince()) || !proto.Equal(q.GetUntil(), tt.req.GetUntil()) {
				t.Fatalf("range = %v", q)
			}
			if len(resp.Msg.GetEntries()) != 1 || resp.Msg.GetNextCursor() != "s=1" || !resp.Msg.GetTruncated() {
				t.Fatalf("resp = %v", resp.Msg)
			}
		})
	}
}

func TestProtectedFlagPassedThrough(t *testing.T) {
	tests := []struct {
		name   string
		result *agentv1.ActionResult
		call   func(apiv1connect.ServiceUnitServiceClient) ([]*agentv1.Unit, error)
		want   map[string]bool
	}{
		{name: "list", result: ok(&agentv1.UnitList{Units: []*agentv1.Unit{
			{Name: "zenitdeck-agent.service", Protected: true}, {Name: "nginx.service"}}}),
			call: func(c apiv1connect.ServiceUnitServiceClient) ([]*agentv1.Unit, error) {
				r, err := c.ListUnits(context.Background(), connect.NewRequest(&apiv1.ListUnitsRequest{ServerId: serverOnline.String()}))
				if err != nil {
					return nil, err
				}
				return r.Msg.GetUnits(), nil
			}, want: map[string]bool{"zenitdeck-agent.service": true, "nginx.service": false}},
		{name: "status", result: ok(&agentv1.Unit{Name: "ssh.service", Protected: true}),
			call: func(c apiv1connect.ServiceUnitServiceClient) ([]*agentv1.Unit, error) {
				r, err := c.GetUnit(context.Background(), connect.NewRequest(&apiv1.GetUnitRequest{ServerId: serverOnline.String(), Unit: "sshd.service"}))
				if err != nil {
					return nil, err
				}
				return []*agentv1.Unit{r.Msg.GetUnit()}, nil
			}, want: map[string]bool{"ssh.service": true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.gw.result = tt.result
			units, err := tt.call(e.client)
			if err != nil {
				t.Fatal(err)
			}
			if len(units) != len(tt.want) {
				t.Fatalf("units = %v", units)
			}
			for _, u := range units {
				if w, ok := tt.want[u.GetName()]; !ok || u.GetProtected() != w {
					t.Fatalf("unit %s protected = %v, want %v", u.GetName(), u.GetProtected(), w)
				}
			}
		})
	}
}

func TestUnresolvedAliasMapped(t *testing.T) {
	err := mapResult(failed("stop sshd.service: unit names could not be resolved for the protected unit check: timeout"))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("code = %v", connect.CodeOf(err))
	}
}

func journalFrame(dropped uint64, msgs ...string) *agentv1.StreamFrame {
	j := &agentv1.JournalEntries{Dropped: dropped}
	for _, m := range msgs {
		j.Entries = append(j.Entries, &agentv1.JournalEntry{Message: m})
	}
	return &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Journal{Journal: j}}
}

func TestFollowJournal(t *testing.T) {
	tests := []struct {
		name      string
		server    uuid.UUID
		req       *apiv1.FollowJournalRequest
		stream    *fakeStream
		openErr   error
		auditErr  error
		cancelAt  int // cancel the client after receiving this many messages (0 = never)
		wantMsgs  []string
		wantDrop  uint64
		wantCode  connect.Code
		wantAudit string
		wantOpen  bool
	}{
		{
			name: "entries then agent EOF", server: serverOnline,
			req:      &apiv1.FollowJournalRequest{Unit: "nginx.service", MaxPriority: u32(4), Grep: "err", Backlog: 10},
			stream:   newFakeStream(io.EOF, journalFrame(0, "a", "b"), journalFrame(0), journalFrame(3, "c")),
			wantMsgs: []string{"a", "b", "c"}, wantDrop: 3, wantAudit: audit.ResultOK, wantOpen: true,
		},
		{
			name: "agent close frame with error", server: serverOnline, req: &apiv1.FollowJournalRequest{},
			stream:   newFakeStream(nil, journalFrame(0, "a"), &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Close{Close: &agentv1.StreamClose{Error: "journalctl exited"}}}),
			wantMsgs: []string{"a"}, wantCode: connect.CodeAborted, wantAudit: audit.ResultOK, wantOpen: true,
		},
		{
			name: "agent close frame regular", server: serverOnline, req: &apiv1.FollowJournalRequest{},
			stream:    newFakeStream(nil, &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Close{Close: &agentv1.StreamClose{}}}),
			wantAudit: audit.ResultOK, wantOpen: true,
		},
		{
			name: "client cancels: stream closed", server: serverOnline, req: &apiv1.FollowJournalRequest{},
			stream: newFakeStream(nil, journalFrame(0, "a")), cancelAt: 1,
			wantMsgs: []string{"a"}, wantCode: connect.CodeCanceled, wantAudit: audit.ResultOK, wantOpen: true,
		},
		{
			name: "idle timeout", server: serverOnline, req: &apiv1.FollowJournalRequest{},
			stream:   newFakeStream(streams.ErrIdleTimeout),
			wantCode: connect.CodeDeadlineExceeded, wantAudit: audit.ResultOK, wantOpen: true,
		},
		{name: "invalid unit", server: serverOnline, req: &apiv1.FollowJournalRequest{Unit: "x"}, wantCode: connect.CodeInvalidArgument},
		{name: "backlog too large", server: serverOnline, req: &apiv1.FollowJournalRequest{Backlog: 1001}, wantCode: connect.CodeInvalidArgument},
		{name: "offline", server: serverOffline, req: &apiv1.FollowJournalRequest{}, wantCode: connect.CodeUnavailable, wantAudit: audit.ResultError},
		{name: "capability disabled", server: serverNoCap, req: &apiv1.FollowJournalRequest{}, wantCode: connect.CodeFailedPrecondition, wantAudit: audit.ResultError},
		{name: "open: not connected", server: serverOnline, req: &apiv1.FollowJournalRequest{}, openErr: streams.ErrNotConnected, wantCode: connect.CodeUnavailable, wantAudit: audit.ResultError, wantOpen: true},
		{name: "open: timeout", server: serverOnline, req: &apiv1.FollowJournalRequest{}, openErr: streams.ErrOpenTimeout, wantCode: connect.CodeUnavailable, wantAudit: audit.ResultError, wantOpen: true},
		{name: "open: limit", server: serverOnline, req: &apiv1.FollowJournalRequest{}, openErr: streams.ErrLimit, wantCode: connect.CodeResourceExhausted, wantAudit: audit.ResultError, wantOpen: true},
		{name: "open: policy rejection", server: serverOnline, req: &apiv1.FollowJournalRequest{},
			openErr: fmt.Errorf("%w: %s", streams.ErrRejected, "denied by local policy"), wantCode: connect.CodeFailedPrecondition, wantAudit: audit.ResultError, wantOpen: true},
		{name: "open: invalid param rejection", server: serverOnline, req: &apiv1.FollowJournalRequest{},
			openErr: fmt.Errorf("%w: %s", streams.ErrRejected, "invalid parameters: backlog"), wantCode: connect.CodeInvalidArgument, wantAudit: audit.ResultError, wantOpen: true},
		{name: "audit failure stops streaming", server: serverOnline, req: &apiv1.FollowJournalRequest{},
			stream: newFakeStream(io.EOF, journalFrame(0, "secret")), auditErr: errors.New("db down"), wantCode: connect.CodeInternal, wantAudit: audit.ResultOK, wantOpen: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.opener.stream, e.opener.err, e.audit.err = tt.stream, tt.openErr, tt.auditErr
			tt.req.ServerId = tt.server.String()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cs, err := e.client.FollowJournal(ctx, connect.NewRequest(tt.req))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			var dropped uint64
			n := 0
			for cs.Receive() {
				n++
				for _, en := range cs.Msg().GetEntries() {
					got = append(got, en.GetMessage())
				}
				dropped += cs.Msg().GetDropped()
				if tt.cancelAt > 0 && n == tt.cancelAt {
					cancel()
				}
			}
			err = cs.Err()
			if codeOf(err) != tt.wantCode {
				t.Fatalf("err = %v, want %v", err, tt.wantCode)
			}
			if strings.Join(got, ",") != strings.Join(tt.wantMsgs, ",") || dropped != tt.wantDrop {
				t.Fatalf("got %v (dropped %d), want %v (%d)", got, dropped, tt.wantMsgs, tt.wantDrop)
			}
			if tt.stream != nil && tt.wantOpen && tt.openErr == nil {
				deadline := time.Now().Add(2 * time.Second)
				for !tt.stream.isClosed() {
					if time.Now().After(deadline) {
						t.Fatal("stream not closed")
					}
					time.Sleep(5 * time.Millisecond)
				}
			}
			e.opener.mu.Lock()
			reqs := e.opener.reqs
			e.opener.mu.Unlock()
			if (len(reqs) == 1) != tt.wantOpen {
				t.Fatalf("open calls = %d", len(reqs))
			}
			if tt.wantOpen {
				checkOpenRequest(t, reqs[0], tt.server, tt.req)
			}
			entries := e.audit.all()
			if tt.wantAudit == "" {
				if len(entries) != 0 {
					t.Fatalf("unexpected audit %v", entries)
				}
				return
			}
			if len(entries) != 1 || entries[0].Action != ActionFollow || entries[0].Result != tt.wantAudit ||
				entries[0].TargetID != tt.server.String() || entries[0].Details["unit"] != tt.req.GetUnit() {
				t.Fatalf("audit = %+v", entries)
			}
		})
	}
}

func checkOpenRequest(t *testing.T, r streams.OpenRequest, server uuid.UUID, req *apiv1.FollowJournalRequest) {
	t.Helper()
	if r.AgentID != server || r.Purpose != agentv1.StreamPurpose_STREAM_PURPOSE_LOG_FOLLOW || r.User != testPrincipal.UserID.String() {
		t.Fatalf("open request %+v", r)
	}
	env, err := testVerifier.Verify(r.Authorization)
	if err != nil {
		t.Fatalf("authorization: %v", err)
	}
	f := env.GetJournalFollow()
	if env.GetActionId() != r.ActionID || env.GetAgentId() != server.String() || env.GetRequestedBy() != "alice" || env.GetAuditId() == "" ||
		f.GetUnit() != req.GetUnit() || f.GetGrep() != req.GetGrep() || f.GetBacklog() != req.GetBacklog() ||
		(req.MaxPriority != nil && f.GetMaxPriority() != req.GetMaxPriority()) {
		t.Fatalf("authorization envelope %v", env)
	}
	if ttl := env.GetExpiresAt().AsTime().Sub(env.GetIssuedAt().AsTime()); ttl != 60*time.Second {
		t.Fatalf("ttl %v", ttl)
	}
}

func TestNewHandlerValidation(t *testing.T) {
	bad := DefaultConfig()
	bad.JournalDefaultLimit = 0
	tests := []struct {
		name string
		cfg  Config
		gw   Gateway
	}{
		{"bad config", bad, &fakeGateway{}},
		{"missing gateway", DefaultConfig(), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := NewHandler(tt.gw, &fakeOpener{}, testSigner, &fakeAuditor{}, nil, tt.cfg); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name string
		mut  func(*Config)
		ok   bool
	}{
		{"defaults", func(*Config) {}, true},
		{"action timeout", func(c *Config) { c.ActionTimeout = Duration{} }, false},
		{"control timeout", func(c *Config) { c.ControlTimeout = Duration{Duration: time.Hour} }, false},
		{"max limit", func(c *Config) { c.JournalMaxLimit = 6000 }, false},
		{"default above max", func(c *Config) { c.JournalDefaultLimit = 600; c.JournalMaxLimit = 500 }, false},
		{"backlog", func(c *Config) { c.FollowMaxBacklog = 2000 }, false},
		{"ttl", func(c *Config) { c.AuthorizationTTL = Duration{Duration: 2 * time.Minute} }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := DefaultConfig()
			tt.mut(&c)
			if err := c.Validate(); (err == nil) != tt.ok {
				t.Fatalf("Validate() = %v", err)
			}
		})
	}
}

type ctxCaptureAuditor struct {
	mu          sync.Mutex
	entries     []audit.Entry
	ctxErr      error
	hasDeadline bool
	remaining   time.Duration
	err         error
	called      int
}

func (a *ctxCaptureAuditor) Write(ctx context.Context, e audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.called++
	a.entries = append(a.entries, e)
	a.ctxErr = ctx.Err()
	if dl, ok := ctx.Deadline(); ok {
		a.hasDeadline = true
		a.remaining = time.Until(dl)
	}
	return a.err
}

func TestControlUnitFailClosedAndCanceledContext(t *testing.T) {
	after := &agentv1.Unit{Name: "nginx.service", ActiveState: "active", UnitFileState: "enabled"}
	tests := []struct {
		name     string
		server   uuid.UUID
		gwRes    *agentv1.ActionResult
		gwErr    error
		auditErr error
		cancel   bool
		wantCode connect.Code
		wantLog  bool
		wantRes  string
	}{
		{name: "canceled ctx success still audited", server: serverOnline, gwRes: ok(after), cancel: true, wantRes: audit.ResultOK},
		{name: "canceled ctx error still audited", server: serverOnline, gwErr: context.Canceled, cancel: true, wantCode: connect.CodeCanceled, wantRes: audit.ResultError},
		{name: "canceled ctx offline still audited", server: serverOffline, cancel: true, wantCode: connect.CodeUnavailable, wantRes: audit.ResultError},
		{name: "audit error on ok fails closed and logs", server: serverOnline, gwRes: ok(after), auditErr: errors.New("audit down"), wantCode: connect.CodeInternal, wantLog: true, wantRes: audit.ResultOK},
		{name: "audit error on fail fails closed and logs", server: serverOffline, auditErr: errors.New("audit down"), wantCode: connect.CodeInternal, wantLog: true, wantRes: audit.ResultError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			gw := &fakeGateway{caps: map[uuid.UUID]*agentv1.Capabilities{serverOnline: {Services: true}}, result: tt.gwRes, err: tt.gwErr}
			aud := &ctxCaptureAuditor{err: tt.auditErr}
			h, err := NewHandler(gw, &fakeOpener{}, testSigner, aud, slog.New(slog.NewTextHandler(&logBuf, nil)), DefaultConfig())
			if err != nil {
				t.Fatal(err)
			}
			ctx := auth.WithPrincipal(context.Background(), testPrincipal)
			if tt.cancel {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			resp, err := h.ControlUnit(ctx, connect.NewRequest(&apiv1.ControlUnitRequest{
				ServerId: tt.server.String(), Unit: "nginx.service", Op: agentv1.UnitOperation_UNIT_OPERATION_RESTART,
			}))
			if codeOf(err) != tt.wantCode {
				t.Fatalf("code = %v (err=%v), want %v", codeOf(err), err, tt.wantCode)
			}
			if tt.wantCode != 0 && resp != nil {
				t.Fatalf("expected nil response on error, got %v", resp)
			}
			if aud.called != 1 {
				t.Fatalf("audit called %d times, want 1", aud.called)
			}
			if aud.ctxErr != nil {
				t.Fatalf("audit received canceled ctx: %v", aud.ctxErr)
			}
			if !aud.hasDeadline || aud.remaining <= 0 || aud.remaining > auditWriteTimeout+time.Second {
				t.Fatalf("audit ctx deadline ok=%v remaining=%v", aud.hasDeadline, aud.remaining)
			}
			if aud.entries[0].Result != tt.wantRes {
				t.Fatalf("audit result = %q, want %q", aud.entries[0].Result, tt.wantRes)
			}
			logged := strings.Contains(logBuf.String(), "audit service control")
			if logged != tt.wantLog {
				t.Fatalf("logged=%v (buf=%q), want %v", logged, logBuf.String(), tt.wantLog)
			}
		})
	}
}

func TestJournalAuditUsesWithoutCancel(t *testing.T) {
	entries := &agentv1.JournalEntries{Entries: []*agentv1.JournalEntry{{Message: "hi"}}}
	t.Run("query", func(t *testing.T) {
		gw := &fakeGateway{caps: map[uuid.UUID]*agentv1.Capabilities{serverOnline: {Services: true}}, result: ok(entries)}
		aud := &ctxCaptureAuditor{}
		h, err := NewHandler(gw, &fakeOpener{}, testSigner, aud, nil, DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(auth.WithPrincipal(context.Background(), testPrincipal))
		cancel()
		if _, err := h.QueryJournal(ctx, connect.NewRequest(&apiv1.QueryJournalRequest{ServerId: serverOnline.String()})); err != nil {
			t.Fatal(err)
		}
		if aud.called != 1 || aud.ctxErr != nil || !aud.hasDeadline {
			t.Fatalf("audit ctx state: called=%d err=%v deadline=%v", aud.called, aud.ctxErr, aud.hasDeadline)
		}
	})
	t.Run("follow", func(t *testing.T) {
		gw := &fakeGateway{caps: map[uuid.UUID]*agentv1.Capabilities{serverOnline: {Services: true}}}
		op := &fakeOpener{stream: newFakeStream(io.EOF)}
		aud := &ctxCaptureAuditor{}
		h, err := NewHandler(gw, op, testSigner, aud, nil, DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(auth.WithPrincipal(context.Background(), testPrincipal))
		cancel()
		err = h.FollowJournal(ctx, connect.NewRequest(&apiv1.FollowJournalRequest{ServerId: serverOnline.String()}), nil)
		if codeOf(err) != connect.CodeCanceled {
			t.Fatalf("err = %v, want Canceled", err)
		}
		if aud.called != 1 || aud.ctxErr != nil || !aud.hasDeadline {
			t.Fatalf("audit ctx state: called=%d err=%v deadline=%v", aud.called, aud.ctxErr, aud.hasDeadline)
		}
	})
}

func TestSanitizeUnitAndErrors(t *testing.T) {
	dirtyName := strings.Repeat("a", MaxUnitNameLen-1) + "é\x00\xff"
	dirtyDesc := strings.Repeat("d", maxUnitDescLen-1) + "é\x00\xff"
	dirtyState := strings.Repeat("s", maxUnitStateLen-1) + "é\x00\xff"
	rawUnit := &agentv1.Unit{
		Name:          dirtyName,
		Description:   dirtyDesc,
		LoadState:     "load\x00ed\xff",
		ActiveState:   dirtyState,
		SubState:      "run\x00ning",
		UnitFileState: "en\x00abled\xff",
	}

	gw := &fakeGateway{caps: map[uuid.UUID]*agentv1.Capabilities{serverOnline: {Services: true}}}
	aud := &fakeAuditor{}
	dirtyPrincipal := auth.Principal{UserID: testPrincipal.UserID, Username: "al\x00ice\xff" + strings.Repeat("é", 150), Role: auth.RoleOperator}
	h, err := NewHandler(gw, &fakeOpener{}, testSigner, aud, nil, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	ctx := auth.WithPrincipal(context.Background(), dirtyPrincipal)

	checkUnit := func(t *testing.T, u *agentv1.Unit) {
		t.Helper()
		for name, val := range map[string]string{
			"Name": u.GetName(), "Description": u.GetDescription(),
			"LoadState": u.GetLoadState(), "ActiveState": u.GetActiveState(),
			"SubState": u.GetSubState(), "UnitFileState": u.GetUnitFileState(),
		} {
			if !textutil.IsClean(val) {
				t.Fatalf("%s not clean: %q", name, val)
			}
		}
		if len(u.GetName()) != MaxUnitNameLen-1 || len(u.GetDescription()) != maxUnitDescLen-1 || len(u.GetActiveState()) != maxUnitStateLen-1 {
			t.Fatalf("rune boundary truncation wrong: name=%d desc=%d active=%d", len(u.GetName()), len(u.GetDescription()), len(u.GetActiveState()))
		}
		if rawUnit.Name != dirtyName || rawUnit.Description != dirtyDesc || rawUnit.ActiveState != dirtyState {
			t.Fatal("original unit proto was mutated")
		}
	}

	gw.result = ok(&agentv1.UnitList{Units: []*agentv1.Unit{rawUnit}})
	lresp, err := h.ListUnits(ctx, connect.NewRequest(&apiv1.ListUnitsRequest{ServerId: serverOnline.String()}))
	if err != nil {
		t.Fatal(err)
	}
	checkUnit(t, lresp.Msg.GetUnits()[0])

	gw.result = ok(rawUnit)
	gresp, err := h.GetUnit(ctx, connect.NewRequest(&apiv1.GetUnitRequest{ServerId: serverOnline.String(), Unit: "nginx.service"}))
	if err != nil {
		t.Fatal(err)
	}
	checkUnit(t, gresp.Msg.GetUnit())

	cresp, err := h.ControlUnit(ctx, connect.NewRequest(&apiv1.ControlUnitRequest{
		ServerId: serverOnline.String(), Unit: "nginx.service", Op: agentv1.UnitOperation_UNIT_OPERATION_START,
	}))
	if err != nil {
		t.Fatal(err)
	}
	checkUnit(t, cresp.Msg.GetUnit())

	entry := aud.all()[0]
	if !textutil.IsClean(entry.Actor) || len(entry.Actor) > audit.MaxFieldLen {
		t.Fatalf("dirty/oversized actor: %q (len %d)", entry.Actor, len(entry.Actor))
	}
	if got := entry.Details["active_state"].(string); !textutil.IsClean(got) || len(got) != maxUnitStateLen-1 {
		t.Fatalf("dirty active_state in audit: %q", got)
	}
	if got := entry.Details["unit_file_state"].(string); !textutil.IsClean(got) {
		t.Fatalf("dirty unit_file_state in audit: %q", got)
	}

	// mapResult with NUL-only message and invalid/multibyte UTF-8 on boundary.
	if err := mapResult(failed("\x00\x00")); !strings.Contains(err.Error(), "action failed on the server") {
		t.Fatalf("NUL-only mapResult = %v", err)
	}
	boundaryErr := strings.Repeat("e", audit.MaxErrorLen-1) + "é\x00\xff"
	merr := mapResult(failed(boundaryErr))
	if msg := errorMessage(merr); !utf8.ValidString(msg) || strings.ContainsRune(msg, 0) || len(msg) != audit.MaxErrorLen-1 {
		t.Fatalf("mapResult msg = %q (len %d)", msg, len(msg))
	}

	// rejectionError sanitizes and truncates on rune boundary.
	rerr := rejectionError(": \x00\xff" + strings.Repeat("r", audit.MaxErrorLen) + "é")
	if msg := errorMessage(rerr); !textutil.IsClean(msg) || len(msg) > len("rejected by agent: ")+audit.MaxErrorLen {
		t.Fatalf("rejectionError msg = %q (len %d)", msg, len(msg))
	}

	// FollowJournal close frame error: NUL-only is treated as clean close, dirty multibyte is truncated cleanly.
	e := newEnv(t)
	e.opener.stream = newFakeStream(nil, &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Close{Close: &agentv1.StreamClose{Error: "\x00\x00"}}})
	cs, err := e.client.FollowJournal(context.Background(), connect.NewRequest(&apiv1.FollowJournalRequest{ServerId: serverOnline.String()}))
	if err != nil {
		t.Fatal(err)
	}
	for cs.Receive() {
	}
	if cs.Err() != nil {
		t.Fatalf("NUL-only close frame err = %v, want nil", cs.Err())
	}

	e2 := newEnv(t)
	closeMsg := strings.Repeat("c", 511) + "é\x00\xff"
	e2.opener.stream = newFakeStream(nil, &agentv1.StreamFrame{Frame: &agentv1.StreamFrame_Close{Close: &agentv1.StreamClose{Error: closeMsg}}})
	cs2, err := e2.client.FollowJournal(context.Background(), connect.NewRequest(&apiv1.FollowJournalRequest{ServerId: serverOnline.String()}))
	if err != nil {
		t.Fatal(err)
	}
	for cs2.Receive() {
	}
	if msg := errorMessage(cs2.Err()); !textutil.IsClean(msg) || msg != "agent ended the log stream: "+strings.Repeat("c", 511) {
		t.Fatalf("dirty close frame msg = %q (len %d)", msg, len(msg))
	}
}
