package accounts

import (
	"errors"
	"fmt"
	"strings"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// AgentProtocol implements Protocol with the users module messages of
// zenitdeck.agent.v1 (users.proto: UserAction, SSHKeyAction).
//
// System accounts are never addressed (the "system" flags stay false), so the
// agent refuses changes to them; protected accounts are refused by both the
// panel configuration and the agent.
type AgentProtocol struct{}

var _ Protocol = AgentProtocol{}

func userAction(a *agentv1.UserAction) func(*agentv1.ActionEnvelope) {
	return func(e *agentv1.ActionEnvelope) { e.Action = &agentv1.ActionEnvelope_Users{Users: a} }
}

func keyAction(a *agentv1.SSHKeyAction) func(*agentv1.ActionEnvelope) {
	return func(e *agentv1.ActionEnvelope) { e.Action = &agentv1.ActionEnvelope_SshKeys{SshKeys: a} }
}

func sudoToAgent(m SudoMode) agentv1.SudoLevel {
	switch m {
	case SudoNone:
		return agentv1.SudoLevel_SUDO_LEVEL_NONE
	case SudoPassword:
		return agentv1.SudoLevel_SUDO_LEVEL_FULL
	case SudoNopasswd:
		return agentv1.SudoLevel_SUDO_LEVEL_NOPASSWD
	}
	return agentv1.SudoLevel_SUDO_LEVEL_UNSPECIFIED
}

func sudoFromAgent(l agentv1.SudoLevel) SudoMode {
	switch l {
	case agentv1.SudoLevel_SUDO_LEVEL_NONE:
		return SudoNone
	case agentv1.SudoLevel_SUDO_LEVEL_FULL:
		return SudoPassword
	case agentv1.SudoLevel_SUDO_LEVEL_NOPASSWD:
		return SudoNopasswd
	}
	return SudoUnspecified
}

func userFromAgent(u *agentv1.LocalUser) LocalUser {
	return LocalUser{
		Name: u.GetName(), UID: u.GetUid(), GID: u.GetGid(), PrimaryGroup: u.GetPrimaryGroup(),
		Groups: u.GetGroups(), Home: u.GetHome(), Shell: u.GetShell(), Comment: u.GetComment(),
		Locked: u.GetLocked(), System: u.GetSystem(), Sudo: sudoFromAgent(u.GetSudo()),
	}
}

func decodeUserList(res *agentv1.ActionResult) (*agentv1.UserList, error) {
	l := res.GetUserList()
	if l == nil {
		return nil, errors.New("agent returned no user list")
	}
	return l, nil
}

func decodeSingleUser(name string) func(*agentv1.ActionResult) (LocalUser, error) {
	return func(res *agentv1.ActionResult) (LocalUser, error) {
		l, err := decodeUserList(res)
		if err != nil {
			return LocalUser{}, err
		}
		for _, u := range l.GetUsers() {
			if u.GetName() == name {
				return userFromAgent(u), nil
			}
		}
		return LocalUser{}, fmt.Errorf("agent result does not contain user %q", name)
	}
}

func decodeNothingUserList(res *agentv1.ActionResult) (Nothing, error) {
	_, err := decodeUserList(res)
	return Nothing{}, err
}

// ListUsers implements Protocol.
func (AgentProtocol) ListUsers(includeSystem bool) Call[[]LocalUser] {
	return Call[[]LocalUser]{
		Summary: "list users",
		Set: userAction(&agentv1.UserAction{Op: &agentv1.UserAction_ListUsers_{
			ListUsers: &agentv1.UserAction_ListUsers{IncludeSystem: includeSystem},
		}}),
		Decode: func(res *agentv1.ActionResult) ([]LocalUser, error) {
			l, err := decodeUserList(res)
			if err != nil {
				return nil, err
			}
			out := make([]LocalUser, 0, len(l.GetUsers()))
			for _, u := range l.GetUsers() {
				out = append(out, userFromAgent(u))
			}
			return out, nil
		},
	}
}

// ListGroups implements Protocol. The agent always returns all groups; the
// caller filters system groups.
func (AgentProtocol) ListGroups(bool) Call[[]LocalGroup] {
	return Call[[]LocalGroup]{
		Summary: "list groups",
		Set:     userAction(&agentv1.UserAction{Op: &agentv1.UserAction_ListGroups_{ListGroups: &agentv1.UserAction_ListGroups{}}}),
		Decode: func(res *agentv1.ActionResult) ([]LocalGroup, error) {
			l := res.GetGroupList()
			if l == nil {
				return nil, errors.New("agent returned no group list")
			}
			out := make([]LocalGroup, 0, len(l.GetGroups()))
			for _, g := range l.GetGroups() {
				out = append(out, LocalGroup{Name: g.GetName(), GID: g.GetGid(), Members: g.GetMembers(), System: g.GetSystem()})
			}
			return out, nil
		},
	}
}

// CreateUser implements Protocol. The sudo mode is not part of useradd: the
// caller sets it with SetSudo afterwards (accountsapi.CreateServerUser).
func (AgentProtocol) CreateUser(s CreateUserSpec) Call[LocalUser] {
	return Call[LocalUser]{
		Summary: "create user " + s.Name,
		Set: userAction(&agentv1.UserAction{Op: &agentv1.UserAction_CreateUser_{CreateUser: &agentv1.UserAction_CreateUser{
			Name: s.Name, Uid: s.UID, Groups: s.Groups, Shell: s.Shell, Comment: s.Comment, CreateHome: s.CreateHome,
		}}}),
		Decode: decodeSingleUser(s.Name),
	}
}

// ModifyUser implements Protocol.
func (AgentProtocol) ModifyUser(s ModifyUserSpec) Call[LocalUser] {
	m := &agentv1.UserAction_ModifyUser{
		Name: s.Name, AddGroups: s.AddGroups, RemoveGroups: s.RemoveGroups, Shell: s.Shell, Comment: s.Comment,
	}
	if s.Locked != nil {
		m.Lock, m.Unlock = *s.Locked, !*s.Locked
	}
	return Call[LocalUser]{
		Summary: "modify user " + s.Name,
		Set:     userAction(&agentv1.UserAction{Op: &agentv1.UserAction_ModifyUser_{ModifyUser: m}}),
		Decode:  decodeSingleUser(s.Name),
	}
}

// DeleteUser implements Protocol.
func (AgentProtocol) DeleteUser(name string, removeHome bool) Call[Nothing] {
	return Call[Nothing]{
		Summary: "delete user " + name,
		Set: userAction(&agentv1.UserAction{Op: &agentv1.UserAction_DeleteUser_{
			DeleteUser: &agentv1.UserAction_DeleteUser{Name: name, RemoveHome: removeHome},
		}}),
		Decode: decodeNothingUserList,
	}
}

// SetSudo implements Protocol (unrestricted commands).
func (AgentProtocol) SetSudo(name string, mode SudoMode) Call[Nothing] {
	return Call[Nothing]{
		Summary: "set sudo of " + name,
		Set: userAction(&agentv1.UserAction{Op: &agentv1.UserAction_SetSudo_{
			SetSudo: &agentv1.UserAction_SetSudo{Name: name, Level: sudoToAgent(mode)},
		}}),
		Decode: decodeNothingUserList,
	}
}

// GetAuthorizedKeys implements Protocol.
func (AgentProtocol) GetAuthorizedKeys(user string) Call[AuthorizedKeys] {
	return Call[AuthorizedKeys]{
		Summary: "list keys of " + user,
		Set: keyAction(&agentv1.SSHKeyAction{Op: &agentv1.SSHKeyAction_ListKeys_{
			ListKeys: &agentv1.SSHKeyAction_ListKeys{User: user},
		}}),
		Decode: decodeAuthorizedKeys,
	}
}

// SetManagedKeys implements Protocol. lines are normalized
// "type base64 [comment]" lines without options (see Lines).
func (AgentProtocol) SetManagedKeys(user string, lines []string) Call[Nothing] {
	keys := make([]*agentv1.AuthorizedKey, 0, len(lines))
	var convErr error
	for _, l := range lines {
		k, err := agentKeyFromLine(l)
		if err != nil {
			convErr = err
			break
		}
		keys = append(keys, k)
	}
	return Call[Nothing]{
		Summary: fmt.Sprintf("set %d managed keys of %s", len(lines), user),
		Set: func(e *agentv1.ActionEnvelope) {
			if convErr != nil {
				return // no action: gateway refuses to send it
			}
			keyAction(&agentv1.SSHKeyAction{Op: &agentv1.SSHKeyAction_SetManagedKeys_{
				SetManagedKeys: &agentv1.SSHKeyAction_SetManagedKeys{User: user, Keys: keys},
			}})(e)
		},
		Decode: func(res *agentv1.ActionResult) (Nothing, error) {
			_, err := decodeAuthorizedKeys(res)
			return Nothing{}, err
		},
	}
}

func agentKeyFromLine(line string) (*agentv1.AuthorizedKey, error) {
	typ, rest, ok := strings.Cut(strings.TrimSpace(line), " ")
	if !ok || typ == "" {
		return nil, errors.New("invalid key line")
	}
	blob, comment, _ := strings.Cut(rest, " ")
	if blob == "" {
		return nil, errors.New("invalid key line")
	}
	return &agentv1.AuthorizedKey{Type: typ, Key: blob, Comment: strings.TrimSpace(comment)}, nil
}

func decodeAuthorizedKeys(res *agentv1.ActionResult) (AuthorizedKeys, error) {
	ak := res.GetAuthorizedKeys()
	if ak == nil {
		return AuthorizedKeys{}, errors.New("agent returned no authorized keys")
	}
	out := AuthorizedKeys{}
	for _, k := range ak.GetManaged() {
		o := ObservedKey{Type: k.GetType(), Fingerprint: k.GetFingerprint(), Comment: k.GetComment()}
		if k.GetType() != "" && k.GetKey() != "" {
			o.Line = KeyLine(k.GetType()+" "+k.GetKey(), k.GetComment())
		}
		out.Managed = append(out.Managed, o)
	}
	for _, k := range ak.GetForeign() {
		out.Foreign = append(out.Foreign, ObservedKey{Type: k.GetType(), Fingerprint: k.GetFingerprint(), Comment: k.GetComment()})
	}
	return out, nil
}
