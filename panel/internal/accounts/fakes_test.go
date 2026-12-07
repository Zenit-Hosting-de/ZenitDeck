package accounts

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"sync"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// The fake protocol encodes operations as JSON in a PingAction payload; the
// fake gateway executes them against an in-memory server state and answers
// with a PingResult payload. This keeps the tests independent of the agent
// proto of the users module.

type fakeOp struct {
	Op    string   `json:"op"`
	User  string   `json:"user,omitempty"`
	Lines []string `json:"lines,omitempty"`
}

type fakeProto struct{}

func pingCall[T any](op fakeOp, decode func(string) (T, error)) Call[T] {
	b, _ := json.Marshal(op)
	return Call[T]{
		Summary: op.Op,
		Set: func(e *agentv1.ActionEnvelope) {
			e.Action = &agentv1.ActionEnvelope_Ping{Ping: &agentv1.PingAction{Payload: string(b)}}
		},
		Decode: func(res *agentv1.ActionResult) (T, error) {
			var zero T
			p := res.GetPing()
			if p == nil {
				return zero, errors.New("no ping result")
			}
			return decode(p.GetPayload())
		},
	}
}

func nothing(string) (Nothing, error) { return Nothing{}, nil }

func (fakeProto) ListUsers(bool) Call[[]LocalUser] {
	return pingCall(fakeOp{Op: "list_users"}, func(s string) ([]LocalUser, error) {
		var out []LocalUser
		return out, json.Unmarshal([]byte(s), &out)
	})
}
func (fakeProto) ListGroups(bool) Call[[]LocalGroup] {
	return pingCall(fakeOp{Op: "list_groups"}, func(string) ([]LocalGroup, error) { return nil, nil })
}
func (fakeProto) CreateUser(s CreateUserSpec) Call[LocalUser] {
	return pingCall(fakeOp{Op: "create", User: s.Name}, func(string) (LocalUser, error) { return LocalUser{Name: s.Name}, nil })
}
func (fakeProto) ModifyUser(s ModifyUserSpec) Call[LocalUser] {
	return pingCall(fakeOp{Op: "modify", User: s.Name}, func(string) (LocalUser, error) { return LocalUser{Name: s.Name}, nil })
}
func (fakeProto) DeleteUser(name string, _ bool) Call[Nothing] {
	return pingCall(fakeOp{Op: "delete", User: name}, nothing)
}
func (fakeProto) SetSudo(name string, _ SudoMode) Call[Nothing] {
	return pingCall(fakeOp{Op: "sudo", User: name}, nothing)
}
func (fakeProto) GetAuthorizedKeys(user string) Call[AuthorizedKeys] {
	return pingCall(fakeOp{Op: "get_keys", User: user}, func(s string) (AuthorizedKeys, error) {
		var ak AuthorizedKeys
		return ak, json.Unmarshal([]byte(s), &ak)
	})
}
func (fakeProto) SetManagedKeys(user string, lines []string) Call[Nothing] {
	return pingCall(fakeOp{Op: "set_keys", User: user, Lines: lines}, nothing)
}

type fakeServer struct {
	connected bool
	usersCap  bool
	managed   map[string][]string // user -> lines
	foreign   map[string]int
	failUser  map[string]string // user -> error message
	calls     []fakeOp
}

type fakeGateway struct {
	mu      sync.Mutex
	servers map[uuid.UUID]*fakeServer
	// beforeExec, if set, runs before an operation is applied (outside the
	// lock); tests use it to interleave concurrent syncs.
	beforeExec func(op fakeOp)
}

func newFakeGateway() *fakeGateway { return &fakeGateway{servers: map[uuid.UUID]*fakeServer{}} }

func (g *fakeGateway) add(id uuid.UUID, connected bool) *fakeServer {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := &fakeServer{connected: connected, usersCap: true, managed: map[string][]string{}, foreign: map[string]int{}, failUser: map[string]string{}}
	g.servers[id] = s
	return s
}

func (g *fakeGateway) server(id uuid.UUID) *fakeServer {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.servers[id]
}

func (g *fakeGateway) IsConnected(id uuid.UUID) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.servers[id]
	return s != nil && s.connected
}

func (g *fakeGateway) Capabilities(id uuid.UUID) (*agentv1.Capabilities, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.servers[id]
	if s == nil || !s.connected {
		return nil, false
	}
	return &agentv1.Capabilities{Users: s.usersCap}, true
}

func (g *fakeGateway) Execute(_ context.Context, r gateway.Request) (*agentv1.ActionResult, error) {
	env := &agentv1.ActionEnvelope{ActionId: uuid.NewString(), AgentId: r.AgentID.String()}
	r.Set(env)
	if env.Action == nil {
		return nil, errors.New("no action set")
	}
	var op fakeOp
	if err := json.Unmarshal([]byte(env.GetPing().GetPayload()), &op); err != nil {
		return nil, err
	}
	g.mu.Lock()
	hook := g.beforeExec
	g.mu.Unlock()
	if hook != nil {
		hook(op)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.servers[r.AgentID]
	if s == nil || !s.connected {
		return nil, gateway.ErrNotConnected
	}
	s.calls = append(s.calls, op)
	fail := func(msg string) *agentv1.ActionResult {
		return &agentv1.ActionResult{ActionId: env.ActionId, Status: agentv1.ResultStatus_RESULT_STATUS_ERROR, Error: msg}
	}
	ok := func(payload any) *agentv1.ActionResult {
		b, _ := json.Marshal(payload)
		return &agentv1.ActionResult{ActionId: env.ActionId, Status: agentv1.ResultStatus_RESULT_STATUS_OK,
			Result: &agentv1.ActionResult_Ping{Ping: &agentv1.PingResult{Payload: string(b)}}}
	}
	if msg, bad := s.failUser[op.User]; bad {
		return fail(msg), nil
	}
	switch op.Op {
	case "set_keys":
		if len(op.Lines) == 0 {
			delete(s.managed, op.User)
		} else {
			s.managed[op.User] = slices.Clone(op.Lines)
		}
		return ok(nil), nil
	case "get_keys":
		ak := AuthorizedKeys{}
		for _, l := range s.managed[op.User] {
			typ, fp, c, err := FingerprintOfLine(l)
			if err != nil {
				return fail("bad line"), nil
			}
			ak.Managed = append(ak.Managed, ObservedKey{Type: typ, Fingerprint: fp, Comment: c, Line: l})
		}
		for range s.foreign[op.User] {
			ak.Foreign = append(ak.Foreign, ObservedKey{Type: "ssh-rsa", Fingerprint: "SHA256:foreign"})
		}
		return ok(ak), nil
	case "list_users":
		return ok([]LocalUser{{Name: "deploy", UID: 1000}}), nil
	}
	return ok(nil), nil
}

func (s *fakeServer) opCount(op string) int {
	n := 0
	for _, c := range s.calls {
		if c.Op == op {
			n++
		}
	}
	return n
}

// discardOutput implements Output.
type discardOutput struct {
	mu   sync.Mutex
	logs []string
}

func (o *discardOutput) Progress(string, int) {}
func (o *discardOutput) Log(m string) {
	o.mu.Lock()
	o.logs = append(o.logs, m)
	o.mu.Unlock()
}

func ed25519GenerateKey() (ed25519.PublicKey, ed25519.PrivateKey, error) {
	return ed25519.GenerateKey(rand.Reader)
}

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }
