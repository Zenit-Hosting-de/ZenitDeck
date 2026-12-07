package accounts

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// SudoMode is the managed sudo right of a user.
type SudoMode int

// Sudo modes.
const (
	SudoUnspecified SudoMode = iota
	SudoNone
	SudoPassword
	SudoNopasswd
)

// Valid reports whether m is a known mode (SudoUnspecified counts as "none"
// for CreateUser).
func (m SudoMode) Valid() bool { return m >= SudoUnspecified && m <= SudoNopasswd }

func (m SudoMode) String() string {
	switch m {
	case SudoNone:
		return "none"
	case SudoPassword:
		return "password"
	case SudoNopasswd:
		return "nopasswd"
	}
	return "unspecified"
}

// LocalUser is a user account on a server as reported by the agent.
type LocalUser struct {
	Name            string
	UID             uint32
	GID             uint32
	PrimaryGroup    string
	Groups          []string
	Home            string
	Shell           string
	Comment         string
	Locked          bool
	System          bool
	Sudo            SudoMode
	ManagedKeyCount int
}

// LocalGroup is a group on a server.
type LocalGroup struct {
	Name    string
	GID     uint32
	Members []string
	System  bool
}

// CreateUserSpec is a validated create request.
type CreateUserSpec struct {
	Name       string
	UID        *uint32
	Shell      string
	Comment    string
	Groups     []string
	CreateHome bool
	Sudo       SudoMode
}

// ModifyUserSpec is a validated modify request (nil = unchanged).
type ModifyUserSpec struct {
	Name         string
	Shell        *string
	Comment      *string
	Locked       *bool
	AddGroups    []string
	RemoveGroups []string
}

// ObservedKey is an authorized_keys entry reported by the agent.
type ObservedKey struct {
	Type        string
	Fingerprint string
	Comment     string
	// Line is the full entry (managed entries only; foreign entries are not
	// transported in full).
	Line string
}

// AuthorizedKeys is the authorized_keys state of a user.
type AuthorizedKeys struct {
	// Managed are the entries of the ZenitDeck-managed block.
	Managed []ObservedKey
	// Foreign are all other entries (never changed by ZenitDeck).
	Foreign []ObservedKey
}

// Call is one typed agent action: Set assigns it to the envelope, Decode
// turns an OK result into T (and rejects unexpected result types).
type Call[T any] struct {
	Summary string
	Set     func(*agentv1.ActionEnvelope)
	Decode  func(*agentv1.ActionResult) (T, error)
}

// Nothing is the result type of actions without a payload.
type Nothing struct{}

// Protocol maps the operations of the agent's users module to typed agent
// actions (zenitdeck.agent.v1). It is implemented next to the agent proto of
// the users module (see the package documentation); the rest of the package
// is independent of the concrete messages.
type Protocol interface {
	ListUsers(includeSystem bool) Call[[]LocalUser]
	ListGroups(includeSystem bool) Call[[]LocalGroup]
	CreateUser(s CreateUserSpec) Call[LocalUser]
	ModifyUser(s ModifyUserSpec) Call[LocalUser]
	DeleteUser(name string, removeHome bool) Call[Nothing]
	SetSudo(name string, mode SudoMode) Call[Nothing]
	// GetAuthorizedKeys reads the managed block and the foreign entries.
	GetAuthorizedKeys(user string) Call[AuthorizedKeys]
	// SetManagedKeys replaces the managed block of user with lines (complete
	// authorized_keys lines without options; empty removes the block).
	SetManagedKeys(user string, lines []string) Call[Nothing]
}

// Gateway is the part of *gateway.Gateway used by the package.
type Gateway interface {
	IsConnected(agentID uuid.UUID) bool
	Capabilities(agentID uuid.UUID) (*agentv1.Capabilities, bool)
	Execute(ctx context.Context, r gateway.Request) (*agentv1.ActionResult, error)
}

var _ Gateway = (*gateway.Gateway)(nil)

// Errors of Agent calls (wrapped; use errors.Is / errors.As).
var (
	ErrNotConnected  = errors.New("server is not connected")
	ErrUsersDisabled = errors.New("user management is disabled by the server's local agent policy")
)

// RejectedError is an action rejected by the agent (ActionAck.reason).
type RejectedError struct{ Reason string }

func (e *RejectedError) Error() string { return "rejected by agent: " + e.Reason }

// ActionError is an action that failed on the server (ActionResult.error).
type ActionError struct {
	Msg      string
	Canceled bool
}

func (e *ActionError) Error() string {
	if e.Canceled {
		return "action canceled on the server"
	}
	return "agent: " + e.Msg
}

// Meta identifies the requester of an action (informative, ends up in the
// agent's local action log).
type Meta struct {
	RequestedBy string
	AuditID     string
}

// Agent executes users-module actions on servers.
type Agent struct {
	gw    Gateway
	proto Protocol
}

// NewAgent returns the agent client.
func NewAgent(gw Gateway, p Protocol) (*Agent, error) {
	if gw == nil || p == nil {
		return nil, errors.New("accounts: missing dependency")
	}
	return &Agent{gw: gw, proto: p}, nil
}

// Protocol returns the action mapping.
func (a *Agent) Protocol() Protocol { return a.proto }

// IsConnected reports whether the server's agent is connected.
func (a *Agent) IsConnected(serverID uuid.UUID) bool { return a.gw.IsConnected(serverID) }

// CheckUsable returns ErrNotConnected or ErrUsersDisabled.
func (a *Agent) CheckUsable(serverID uuid.UUID) error {
	caps, ok := a.gw.Capabilities(serverID)
	if !ok {
		return ErrNotConnected
	}
	if !caps.GetUsers() {
		return ErrUsersDisabled
	}
	return nil
}

// Run executes c on a server within timeout.
func Run[T any](ctx context.Context, a *Agent, serverID uuid.UUID, m Meta, timeout time.Duration, c Call[T]) (T, error) {
	var zero T
	if err := a.CheckUsable(serverID); err != nil {
		return zero, err
	}
	if c.Set == nil || c.Decode == nil {
		return zero, errors.New("accounts: incomplete agent call")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := a.gw.Execute(ctx, gateway.Request{AgentID: serverID, RequestedBy: m.RequestedBy, AuditID: m.AuditID, Set: c.Set})
	if err != nil {
		return zero, mapGatewayError(err)
	}
	if err := CheckResult(res); err != nil {
		return zero, err
	}
	v, err := c.Decode(res)
	if err != nil {
		return zero, fmt.Errorf("unexpected answer from agent: %w", err)
	}
	return v, nil
}

// CheckResult maps a non-OK result to *ActionError.
func CheckResult(res *agentv1.ActionResult) error {
	switch res.GetStatus() {
	case agentv1.ResultStatus_RESULT_STATUS_OK:
		return nil
	case agentv1.ResultStatus_RESULT_STATUS_CANCELED:
		return &ActionError{Canceled: true}
	}
	msg := cleanMsg(res.GetError(), 1000)
	if msg == "" {
		msg = "action failed"
	}
	return &ActionError{Msg: msg}
}

func mapGatewayError(err error) error {
	switch {
	case errors.Is(err, gateway.ErrNotConnected), errors.Is(err, gateway.ErrDisconnected):
		return fmt.Errorf("%w: %w", ErrNotConnected, err)
	case errors.Is(err, gateway.ErrRejected):
		reason := strings.TrimPrefix(strings.TrimPrefix(err.Error(), gateway.ErrRejected.Error()), ": ")
		return &RejectedError{Reason: cleanMsg(reason, 500)}
	}
	return err
}

// cleanMsg removes control characters and bounds the length.
func cleanMsg(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	return truncate(s, n)
}
