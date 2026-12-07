// Package accounts implements the action handlers for local users, groups,
// sudo rights and SSH keys (Phase 1 step 8): the "users" and "ssh_keys"
// fields of ActionEnvelope.action.
//
// Both require the local policy capability "users" (policy.users in
// agent.json); the "accounts" section narrows what they may do
// (agent/internal/accounts.Config).
package accounts

import (
	"context"
	"errors"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/accounts"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Kinds of the ActionEnvelope.action oneof handled here.
const (
	KindUsers   = "users"
	KindSSHKeys = "ssh_keys"
)

// Manager is implemented by *accounts.Manager.
type Manager interface {
	ValidateUserAction(a *agentv1.UserAction) error
	DoUserAction(ctx context.Context, a *agentv1.UserAction) (accounts.UserActionResult, error)
	ValidateSSHKeyAction(a *agentv1.SSHKeyAction) error
	DoSSHKeyAction(ctx context.Context, a *agentv1.SSHKeyAction) (*agentv1.AuthorizedKeys, error)
}

// Register adds the users and ssh_keys handlers to d.
func Register(d *actions.Dispatcher, m Manager) {
	d.Register(KindUsers, UsersHandler{Manager: m})
	d.Register(KindSSHKeys, SSHKeysHandler{Manager: m})
}

// UsersHandler handles UserAction.
type UsersHandler struct {
	Manager Manager
}

// Capability implements actions.Handler.
func (UsersHandler) Capability() config.Capability { return config.CapabilityUsers }

// Validate implements actions.Handler. It reads the account databases but
// changes nothing.
func (h UsersHandler) Validate(env *agentv1.ActionEnvelope) error {
	a := env.GetUsers()
	if a == nil || a.GetOp() == nil {
		return errors.New("user action without operation")
	}
	return h.Manager.ValidateUserAction(a)
}

// Execute implements actions.Handler.
func (h UsersHandler) Execute(ctx context.Context, env *agentv1.ActionEnvelope, _ actions.ProgressFunc) (*agentv1.ActionResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	res, err := h.Manager.DoUserAction(ctx, env.GetUsers())
	if err != nil {
		return nil, err
	}
	if ul := accounts.AsUserList(res); ul != nil {
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_UserList{UserList: ul}}, nil
	}
	if gl := accounts.AsGroupList(res); gl != nil {
		return &agentv1.ActionResult{Result: &agentv1.ActionResult_GroupList{GroupList: gl}}, nil
	}
	return nil, errors.New("user action returned no result")
}

// SSHKeysHandler handles SSHKeyAction.
type SSHKeysHandler struct {
	Manager Manager
}

// Capability implements actions.Handler.
func (SSHKeysHandler) Capability() config.Capability { return config.CapabilityUsers }

// Validate implements actions.Handler.
func (h SSHKeysHandler) Validate(env *agentv1.ActionEnvelope) error {
	a := env.GetSshKeys()
	if a == nil || a.GetOp() == nil {
		return errors.New("ssh key action without operation")
	}
	return h.Manager.ValidateSSHKeyAction(a)
}

// Execute implements actions.Handler.
func (h SSHKeysHandler) Execute(ctx context.Context, env *agentv1.ActionEnvelope, _ actions.ProgressFunc) (*agentv1.ActionResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	keys, err := h.Manager.DoSSHKeyAction(ctx, env.GetSshKeys())
	if err != nil {
		return nil, err
	}
	return &agentv1.ActionResult{Result: &agentv1.ActionResult_AuthorizedKeys{AuthorizedKeys: keys}}, nil
}
