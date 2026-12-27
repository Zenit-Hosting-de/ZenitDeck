package actions

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/nonce"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// fakeHandler requires a capability; used to test the policy step.
type fakeHandler struct{ capability config.Capability }

func (f fakeHandler) Capability() config.Capability        { return f.capability }
func (fakeHandler) Validate(*agentv1.ActionEnvelope) error { return nil }
func (fakeHandler) Execute(ctx context.Context, _ *agentv1.ActionEnvelope, _ ProgressFunc) (*agentv1.ActionResult, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

type fixture struct {
	priv     ed25519.PrivateKey
	verifier *Verifier
	now      time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	keys, err := security.NewVerifier([]*agentv1.SigningKey{{KeyId: "k1", PublicKey: pub}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	nc, _ := nonce.Open("")
	d := NewDispatcher()
	RegisterBuiltin(d, func() time.Time { return now }, func(context.Context) *agentv1.Inventory {
		return &agentv1.Inventory{Hostname: "h"}
	})
	return &fixture{
		priv: priv,
		now:  now,
		verifier: &Verifier{
			AgentID: "agent-1", Keys: keys, Nonces: nc, Dispatcher: d,
			Policy: config.Default().Policy,
			Now:    func() time.Time { return now },
		},
	}
}

func (f *fixture) env(mod func(e *agentv1.ActionEnvelope)) *agentv1.ActionEnvelope {
	nonceBytes := make([]byte, 16)
	_, _ = rand.Read(nonceBytes)
	e := &agentv1.ActionEnvelope{
		ActionId:    "act-1",
		AgentId:     "agent-1",
		IssuedAt:    timestamppb.New(f.now),
		ExpiresAt:   timestamppb.New(f.now.Add(60 * time.Second)),
		Nonce:       nonceBytes,
		RequestedBy: "alice",
		AuditId:     "audit-1",
		Action:      &agentv1.ActionEnvelope_Ping{Ping: &agentv1.PingAction{Payload: "hello"}},
	}
	if mod != nil {
		mod(e)
	}
	return e
}

func (f *fixture) sign(t *testing.T, e *agentv1.ActionEnvelope) *agentv1.SignedAction {
	t.Helper()
	sa, err := security.SignAction(f.priv, "k1", e)
	if err != nil {
		t.Fatal(err)
	}
	return sa
}

func TestVerifyPipeline(t *testing.T) {
	replayed := newFixture(t)
	replayEnv := replayed.env(nil)

	tests := []struct {
		name       string
		fixture    *fixture
		build      func(t *testing.T, f *fixture) *agentv1.SignedAction
		setup      func(t *testing.T, f *fixture)
		wantReason string
	}{
		{
			name:  "valid",
			build: func(t *testing.T, f *fixture) *agentv1.SignedAction { return f.sign(t, f.env(nil)) },
		},
		{
			name: "bad signature",
			build: func(t *testing.T, f *fixture) *agentv1.SignedAction {
				sa := f.sign(t, f.env(nil))
				sa.Signature[0] ^= 0xff
				return sa
			},
			wantReason: ReasonBadSignature,
		},
		{
			name: "tampered payload",
			build: func(t *testing.T, f *fixture) *agentv1.SignedAction {
				sa := f.sign(t, f.env(nil))
				sa.Payload[len(sa.Payload)-1] ^= 0x01
				return sa
			},
			wantReason: ReasonBadSignature,
		},
		{
			name: "unknown key",
			build: func(t *testing.T, f *fixture) *agentv1.SignedAction {
				sa := f.sign(t, f.env(nil))
				sa.KeyId = "k2"
				return sa
			},
			wantReason: ReasonUnknownKey,
		},
		{
			name: "wrong agent",
			build: func(t *testing.T, f *fixture) *agentv1.SignedAction {
				return f.sign(t, f.env(func(e *agentv1.ActionEnvelope) { e.AgentId = "agent-2" }))
			},
			wantReason: ReasonWrongAgent,
		},
		{
			name: "expired",
			build: func(t *testing.T, f *fixture) *agentv1.SignedAction {
				return f.sign(t, f.env(func(e *agentv1.ActionEnvelope) {
					e.IssuedAt = timestamppb.New(f.now.Add(-2 * time.Minute))
					e.ExpiresAt = timestamppb.New(f.now.Add(-31 * time.Second))
				}))
			},
			wantReason: ReasonExpired,
		},
		{
			name: "expired but within skew",
			build: func(t *testing.T, f *fixture) *agentv1.SignedAction {
				return f.sign(t, f.env(func(e *agentv1.ActionEnvelope) {
					e.IssuedAt = timestamppb.New(f.now.Add(-80 * time.Second))
					e.ExpiresAt = timestamppb.New(f.now.Add(-20 * time.Second))
				}))
			},
		},
		{
			name: "future",
			build: func(t *testing.T, f *fixture) *agentv1.SignedAction {
				return f.sign(t, f.env(func(e *agentv1.ActionEnvelope) {
					e.IssuedAt = timestamppb.New(f.now.Add(31 * time.Second))
					e.ExpiresAt = timestamppb.New(f.now.Add(91 * time.Second))
				}))
			},
			wantReason: ReasonNotYetValid,
		},
		{
			name: "future within skew",
			build: func(t *testing.T, f *fixture) *agentv1.SignedAction {
				return f.sign(t, f.env(func(e *agentv1.ActionEnvelope) {
					e.IssuedAt = timestamppb.New(f.now.Add(25 * time.Second))
					e.ExpiresAt = timestamppb.New(f.now.Add(85 * time.Second))
				}))
			},
		},
		{
			name: "lifetime too long",
			build: func(t *testing.T, f *fixture) *agentv1.SignedAction {
				return f.sign(t, f.env(func(e *agentv1.ActionEnvelope) {
					e.ExpiresAt = timestamppb.New(f.now.Add(24 * time.Hour))
				}))
			},
			wantReason: ReasonMalformed,
		},
		{
			name: "missing timestamps",
			build: func(t *testing.T, f *fixture) *agentv1.SignedAction {
				return f.sign(t, f.env(func(e *agentv1.ActionEnvelope) { e.IssuedAt = nil }))
			},
			wantReason: ReasonMalformed,
		},
		{
			name: "short nonce",
			build: func(t *testing.T, f *fixture) *agentv1.SignedAction {
				return f.sign(t, f.env(func(e *agentv1.ActionEnvelope) { e.Nonce = []byte("short") }))
			},
			wantReason: ReasonMalformed,
		},
		{
			name:    "replay",
			fixture: replayed,
			setup: func(t *testing.T, f *fixture) {
				if _, _, err := f.verifier.Verify(f.sign(t, replayEnv)); err != nil {
					t.Fatal(err)
				}
			},
			build: func(t *testing.T, f *fixture) *agentv1.SignedAction {
				return f.sign(t, replayEnv)
			},
			wantReason: ReasonReplay,
		},
		{
			name: "policy denied",
			setup: func(t *testing.T, f *fixture) {
				d := NewDispatcher()
				d.Register("ping", fakeHandler{capability: config.CapabilityTerminal})
				f.verifier.Dispatcher = d
				f.verifier.Policy.Terminal = false
			},
			build:      func(t *testing.T, f *fixture) *agentv1.SignedAction { return f.sign(t, f.env(nil)) },
			wantReason: ReasonPolicy,
		},
		{
			name: "unsupported action",
			setup: func(t *testing.T, f *fixture) {
				f.verifier.Dispatcher = NewDispatcher()
			},
			build:      func(t *testing.T, f *fixture) *agentv1.SignedAction { return f.sign(t, f.env(nil)) },
			wantReason: ReasonUnsupported,
		},
		{
			name: "no action set",
			build: func(t *testing.T, f *fixture) *agentv1.SignedAction {
				return f.sign(t, f.env(func(e *agentv1.ActionEnvelope) { e.Action = nil }))
			},
			wantReason: ReasonUnsupported,
		},
		{
			name: "invalid parameters",
			build: func(t *testing.T, f *fixture) *agentv1.SignedAction {
				big := make([]byte, MaxPingPayload+1)
				for i := range big {
					big[i] = 'a'
				}
				return f.sign(t, f.env(func(e *agentv1.ActionEnvelope) {
					e.Action = &agentv1.ActionEnvelope_Ping{Ping: &agentv1.PingAction{Payload: string(big)}}
				}))
			},
			wantReason: ReasonInvalidParam,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := tt.fixture
			if f == nil {
				f = newFixture(t)
			}
			if tt.setup != nil {
				tt.setup(t, f)
			}
			acc, _, err := f.verifier.Verify(tt.build(t, f))
			if tt.wantReason == "" {
				if err != nil {
					t.Fatalf("unexpected rejection: %v", err)
				}
				if acc.Kind != "ping" {
					t.Fatalf("kind = %q", acc.Kind)
				}
				return
			}
			var re *RejectError
			if !errors.As(err, &re) {
				t.Fatalf("err = %v, want RejectError(%q)", err, tt.wantReason)
			}
			if re.Reason != tt.wantReason {
				t.Fatalf("reason = %q, want %q (%v)", re.Reason, tt.wantReason, err)
			}
		})
	}
}

func TestExecute(t *testing.T) {
	f := newFixture(t)
	tests := []struct {
		name       string
		env        *agentv1.ActionEnvelope
		handler    Handler
		cancel     bool
		wantStatus agentv1.ResultStatus
		check      func(t *testing.T, r *agentv1.ActionResult)
	}{
		{
			name:       "ping",
			env:        f.env(nil),
			handler:    PingHandler{Now: func() time.Time { return f.now }},
			wantStatus: agentv1.ResultStatus_RESULT_STATUS_OK,
			check: func(t *testing.T, r *agentv1.ActionResult) {
				if r.GetPing().GetPayload() != "hello" || !r.GetPing().GetAgentTime().AsTime().Equal(f.now) {
					t.Fatalf("ping result %v", r)
				}
			},
		},
		{
			name: "inventory",
			env: f.env(func(e *agentv1.ActionEnvelope) {
				e.Action = &agentv1.ActionEnvelope_Inventory{Inventory: &agentv1.InventoryAction{}}
			}),
			handler: InventoryHandler{Collect: func(context.Context) *agentv1.Inventory {
				return &agentv1.Inventory{Hostname: "srv1"}
			}},
			wantStatus: agentv1.ResultStatus_RESULT_STATUS_OK,
			check: func(t *testing.T, r *agentv1.ActionResult) {
				if r.GetInventory().GetHostname() != "srv1" {
					t.Fatalf("inventory result %v", r)
				}
			},
		},
		{
			name:       "canceled",
			env:        f.env(nil),
			handler:    fakeHandler{},
			cancel:     true,
			wantStatus: agentv1.ResultStatus_RESULT_STATUS_CANCELED,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancel {
				cancel()
			}
			r := Execute(ctx, &Accepted{Envelope: tt.env, Kind: Kind(tt.env), Handler: tt.handler}, nil)
			if r.GetActionId() != "act-1" || r.GetStatus() != tt.wantStatus {
				t.Fatalf("result %v", r)
			}
			if tt.check != nil {
				tt.check(t, r)
			}
		})
	}
}

func TestDispatcherRegister(t *testing.T) {
	d := NewDispatcher()
	d.Register("ping", PingHandler{})
	tests := []struct {
		name string
		kind string
	}{
		{"duplicate", "ping"},
		{"unknown kind", "nope"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("expected panic")
				}
			}()
			d.Register(tt.kind, PingHandler{})
		})
	}
	if got := d.Kinds(); len(got) != 1 || got[0] != "ping" {
		t.Fatalf("kinds %v", got)
	}
}

type funcHandler struct {
	capFn      func() config.Capability
	validateFn func(*agentv1.ActionEnvelope) error
	execFn     func(context.Context, *agentv1.ActionEnvelope, ProgressFunc) (*agentv1.ActionResult, error)
}

func (f funcHandler) Capability() config.Capability {
	if f.capFn != nil {
		return f.capFn()
	}
	return config.CapabilityNone
}

func (f funcHandler) Validate(env *agentv1.ActionEnvelope) error {
	if f.validateFn != nil {
		return f.validateFn(env)
	}
	return nil
}

func (f funcHandler) Execute(ctx context.Context, env *agentv1.ActionEnvelope, p ProgressFunc) (*agentv1.ActionResult, error) {
	if f.execFn != nil {
		return f.execFn(ctx, env, p)
	}
	return nil, nil
}

func TestDispatcherNilAndRegisterNil(t *testing.T) {
	var nilDisp *Dispatcher
	if h, ok := nilDisp.Lookup("ping"); ok || h != nil {
		t.Fatalf("nil Lookup = (%v, %v)", h, ok)
	}
	if kinds := nilDisp.Kinds(); len(kinds) != 0 {
		t.Fatalf("nil Kinds = %v", kinds)
	}
	if got := Kind(nil); got != "" {
		t.Fatalf("Kind(nil) = %q", got)
	}
	d := NewDispatcher()
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on nil handler registration")
		}
	}()
	d.Register("ping", nil)
}

func TestExecuteNilPanicAndDeadline(t *testing.T) {
	f := newFixture(t)
	env := f.env(nil)

	t.Run("nil accepted", func(t *testing.T) {
		r := Execute(context.Background(), nil, nil)
		if r.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_ERROR || r.GetError() == "" {
			t.Fatalf("got %v", r)
		}
	})
	t.Run("nil envelope", func(t *testing.T) {
		r := Execute(context.Background(), &Accepted{Handler: PingHandler{}}, nil)
		if r.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_ERROR || r.GetError() == "" {
			t.Fatalf("got %v", r)
		}
	})
	t.Run("nil handler", func(t *testing.T) {
		r := Execute(context.Background(), &Accepted{Envelope: env}, nil)
		if r.GetActionId() != "act-1" || r.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_ERROR {
			t.Fatalf("got %v", r)
		}
	})
	t.Run("nil ctx", func(t *testing.T) {
		var nilCtx context.Context
		r := Execute(nilCtx, &Accepted{Envelope: env, Handler: PingHandler{Now: func() time.Time { return f.now }}}, nil)
		if r.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_OK {
			t.Fatalf("got %v", r)
		}
	})
	t.Run("handler panic recovered without leaking secret", func(t *testing.T) {
		h := funcHandler{execFn: func(context.Context, *agentv1.ActionEnvelope, ProgressFunc) (*agentv1.ActionResult, error) {
			panic("SECRET_VALUE")
		}}
		r := Execute(context.Background(), &Accepted{Envelope: env, Handler: h}, nil)
		if r.GetActionId() != "act-1" || r.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_ERROR {
			t.Fatalf("got %v", r)
		}
		if strings.Contains(r.GetError(), "SECRET_VALUE") || !strings.Contains(r.GetError(), "panicked") {
			t.Fatalf("unexpected error %q", r.GetError())
		}
	})
	t.Run("progress panic recovered", func(t *testing.T) {
		h := funcHandler{execFn: func(_ context.Context, _ *agentv1.ActionEnvelope, p ProgressFunc) (*agentv1.ActionResult, error) {
			p("step", 50)
			return &agentv1.ActionResult{}, nil
		}}
		r := Execute(context.Background(), &Accepted{Envelope: env, Handler: h}, func(string, uint32) {
			panic("PROGRESS_SECRET")
		})
		if r.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_ERROR || strings.Contains(r.GetError(), "PROGRESS_SECRET") {
			t.Fatalf("got %v", r)
		}
	})
	t.Run("deadline exceeded reports error not canceled", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		h := funcHandler{execFn: func(ctx context.Context, _ *agentv1.ActionEnvelope, _ ProgressFunc) (*agentv1.ActionResult, error) {
			return nil, errors.New("operation timed out")
		}}
		r := Execute(ctx, &Accepted{Envelope: env, Handler: h}, nil)
		if r.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_ERROR || r.GetError() != "operation timed out" {
			t.Fatalf("got %v", r)
		}
	})
	t.Run("inventory nil collector", func(t *testing.T) {
		r := Execute(context.Background(), &Accepted{Envelope: env, Handler: InventoryHandler{}}, nil)
		if r.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_ERROR || !strings.Contains(r.GetError(), "not configured") {
			t.Fatalf("got %v", r)
		}
	})
	t.Run("inventory canceled skips collect", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		called := false
		h := InventoryHandler{Collect: func(context.Context) *agentv1.Inventory {
			called = true
			return &agentv1.Inventory{}
		}}
		r := Execute(ctx, &Accepted{Envelope: env, Handler: h}, nil)
		if called || r.GetStatus() != agentv1.ResultStatus_RESULT_STATUS_CANCELED {
			t.Fatalf("called=%v result=%v", called, r)
		}
	})
}

func TestVerifyEdgeCases(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(t *testing.T, f *fixture) *Verifier
		build      func(t *testing.T, f *fixture) *agentv1.SignedAction
		wantReason string
	}{
		{
			name:       "nil verifier",
			setup:      func(t *testing.T, f *fixture) *Verifier { return nil },
			build:      func(t *testing.T, f *fixture) *agentv1.SignedAction { return f.sign(t, f.env(nil)) },
			wantReason: ReasonMalformed,
		},
		{
			name: "nil keys",
			setup: func(t *testing.T, f *fixture) *Verifier {
				f.verifier.Keys = nil
				return f.verifier
			},
			build:      func(t *testing.T, f *fixture) *agentv1.SignedAction { return f.sign(t, f.env(nil)) },
			wantReason: ReasonUnknownKey,
		},
		{
			name:       "nil signed action",
			setup:      func(t *testing.T, f *fixture) *Verifier { return f.verifier },
			build:      func(t *testing.T, f *fixture) *agentv1.SignedAction { return nil },
			wantReason: ReasonMalformed,
		},
		{
			name: "empty agent id fails closed",
			setup: func(t *testing.T, f *fixture) *Verifier {
				f.verifier.AgentID = ""
				return f.verifier
			},
			build: func(t *testing.T, f *fixture) *agentv1.SignedAction {
				return f.sign(t, f.env(func(e *agentv1.ActionEnvelope) { e.AgentId = "" }))
			},
			wantReason: ReasonWrongAgent,
		},
		{
			name:  "invalid timestamp nanos",
			setup: func(t *testing.T, f *fixture) *Verifier { return f.verifier },
			build: func(t *testing.T, f *fixture) *agentv1.SignedAction {
				return f.sign(t, f.env(func(e *agentv1.ActionEnvelope) {
					e.IssuedAt = &timestamppb.Timestamp{Seconds: f.now.Unix(), Nanos: 1_000_000_000}
				}))
			},
			wantReason: ReasonMalformed,
		},
		{
			name: "nil nonces",
			setup: func(t *testing.T, f *fixture) *Verifier {
				f.verifier.Nonces = nil
				return f.verifier
			},
			build:      func(t *testing.T, f *fixture) *agentv1.SignedAction { return f.sign(t, f.env(nil)) },
			wantReason: ReasonNonceStore,
		},
		{
			name: "nil dispatcher",
			setup: func(t *testing.T, f *fixture) *Verifier {
				f.verifier.Dispatcher = nil
				return f.verifier
			},
			build:      func(t *testing.T, f *fixture) *agentv1.SignedAction { return f.sign(t, f.env(nil)) },
			wantReason: ReasonUnsupported,
		},
		{
			name: "negative skew and max lifetime use defaults",
			setup: func(t *testing.T, f *fixture) *Verifier {
				f.verifier.Skew = -time.Minute
				f.verifier.MaxLifetime = -time.Minute
				return f.verifier
			},
			build: func(t *testing.T, f *fixture) *agentv1.SignedAction { return f.sign(t, f.env(nil)) },
		},
		{
			name: "validate panic rejected",
			setup: func(t *testing.T, f *fixture) *Verifier {
				d := NewDispatcher()
				d.Register("ping", funcHandler{validateFn: func(*agentv1.ActionEnvelope) error { panic("VALIDATE_SECRET") }})
				f.verifier.Dispatcher = d
				return f.verifier
			},
			build:      func(t *testing.T, f *fixture) *agentv1.SignedAction { return f.sign(t, f.env(nil)) },
			wantReason: ReasonInvalidParam,
		},
		{
			name: "capability panic rejected",
			setup: func(t *testing.T, f *fixture) *Verifier {
				d := NewDispatcher()
				d.Register("ping", funcHandler{capFn: func() config.Capability { panic("CAP_SECRET") }})
				f.verifier.Dispatcher = d
				return f.verifier
			},
			build:      func(t *testing.T, f *fixture) *agentv1.SignedAction { return f.sign(t, f.env(nil)) },
			wantReason: ReasonUnsupported,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			v := tt.setup(t, f)
			sa := tt.build(t, f)
			acc, _, err := v.Verify(sa)
			if tt.wantReason == "" {
				if err != nil || acc == nil {
					t.Fatalf("got (%v, %v), want accepted", acc, err)
				}
				return
			}
			var re *RejectError
			if !errors.As(err, &re) || re.Reason != tt.wantReason {
				t.Fatalf("err = %v, want RejectError(%q)", err, tt.wantReason)
			}
			if strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("error leaked panic detail: %q", err.Error())
			}
		})
	}
}

func TestDispatcherConcurrentAccess(t *testing.T) {
	d := NewDispatcher()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.Register("ping", PingHandler{})
	}()
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				_, _ = d.Lookup("ping")
				_ = d.Kinds()
			}
		}()
	}
	wg.Wait()
}
