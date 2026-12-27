package accountsapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/accounts"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// Audit actions of AccountService (SetAuthorizedKeys: accounts.AuditAuthorizedSet).
const (
	AuditUserCreate = "server_user.create"
	AuditUserModify = "server_user.modify"
	AuditUserDelete = "server_user.delete"
	AuditUserSudo   = "server_user.sudo"
)

// KeyStore is the part of *accounts.Library used by AccountHandler.
type KeyStore interface {
	Desired(ctx context.Context, serverID uuid.UUID, user string) ([]accounts.EffectiveKey, *sqlc.SshKeySyncState, error)
	KeysByFingerprint(ctx context.Context, fps []string) (map[string]sqlc.SshKey, error)
	SetServerKeys(ctx context.Context, a accounts.Actor, serverID uuid.UUID, user string, keyIDs []uuid.UUID, inline []string) (accounts.SetServerKeysResult, error)
	ForgetServerUser(ctx context.Context, serverID uuid.UUID, user string) error
}

var _ KeyStore = (*accounts.Library)(nil)

// AccountHandler implements apiv1connect.AccountServiceHandler.
type AccountHandler struct {
	agent *accounts.Agent
	keys  KeyStore
	audit Auditor
	cfg   accounts.Config
	log   *slog.Logger
	now   func() time.Time
}

var _ apiv1connect.AccountServiceHandler = (*AccountHandler)(nil)

// NewAccountHandler returns the handler.
func NewAccountHandler(agent *accounts.Agent, keys KeyStore, al Auditor, cfg accounts.Config, log *slog.Logger) (*AccountHandler, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if agent == nil || keys == nil || al == nil {
		return nil, errors.New("accountsapi: missing dependency")
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &AccountHandler{agent: agent, keys: keys, audit: al, cfg: cfg, log: log.With("component", "accountsapi"), now: time.Now}, nil
}

func (h *AccountHandler) meta(ctx context.Context, auditID string) accounts.Meta {
	p, _ := auth.PrincipalFrom(ctx)
	return accounts.Meta{RequestedBy: p.Username, AuditID: auditID}
}

// ListServerUsers lists the local users of a server.
func (h *AccountHandler) ListServerUsers(ctx context.Context, req *connect.Request[apiv1.ListServerUsersRequest]) (*connect.Response[apiv1.ListServerUsersResponse], error) {
	id, err := parseID(req.Msg.GetServerId(), "server id")
	if err != nil {
		return nil, err
	}
	users, err := accounts.Run(ctx, h.agent, id, h.meta(ctx, ""), h.cfg.ActionTimeout.Duration, h.agent.Protocol().ListUsers(req.Msg.GetIncludeSystem()))
	if err != nil {
		return nil, mapError(h.log, err)
	}
	sort.Slice(users, func(i, j int) bool { return users[i].Name < users[j].Name })
	out := make([]*apiv1.ServerUser, 0, len(users))
	for _, u := range users {
		if u.System && !req.Msg.GetIncludeSystem() {
			continue
		}
		out = append(out, userToProto(u, h.cfg))
	}
	return connect.NewResponse(&apiv1.ListServerUsersResponse{Users: out}), nil
}

// ListServerGroups lists the local groups of a server.
func (h *AccountHandler) ListServerGroups(ctx context.Context, req *connect.Request[apiv1.ListServerGroupsRequest]) (*connect.Response[apiv1.ListServerGroupsResponse], error) {
	id, err := parseID(req.Msg.GetServerId(), "server id")
	if err != nil {
		return nil, err
	}
	groups, err := accounts.Run(ctx, h.agent, id, h.meta(ctx, ""), h.cfg.ActionTimeout.Duration, h.agent.Protocol().ListGroups(req.Msg.GetIncludeSystem()))
	if err != nil {
		return nil, mapError(h.log, err)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Name < groups[j].Name })
	out := make([]*apiv1.ServerGroup, 0, len(groups))
	for _, g := range groups {
		if g.System && !req.Msg.GetIncludeSystem() {
			continue
		}
		out = append(out, groupToProto(g))
	}
	return connect.NewResponse(&apiv1.ListServerGroupsResponse{Groups: out}), nil
}

// userChange runs an audited user management action: fresh second factor
// (if required), validation, agent call, audit record with the result.
func (h *AccountHandler) userChange(ctx context.Context, e *audit.Entry, needMFA bool, validate func() error, run func(auditID string) error) error {
	p, _ := auth.PrincipalFrom(ctx)
	auditID := uuid.NewString()
	e.Details["audit_id"] = auditID
	if needMFA && !freshMFACtx(ctx, p, h.now(), h.cfg.FreshMFAWindow.Duration) {
		e.Result, e.Error = audit.ResultDenied, "fresh second factor required"
		if err := h.writeAudit(ctx, *e); err != nil {
			h.log.Error("audit write", "action", e.Action, "err", err)
			return connect.NewError(connect.CodeInternal, errors.New("audit failed"))
		}
		return auth.FreshMFAError()
	}
	err := validate()
	if err == nil {
		err = run(auditID)
	}
	if err != nil {
		err = mapError(h.log, err)
		e.Result, e.Error = audit.ResultError, errorMessage(err)
		if aerr := h.writeAudit(ctx, *e); aerr != nil {
			h.log.Error("audit write", "action", e.Action, "err", aerr)
		}
		return err
	}
	if aerr := h.writeAudit(ctx, *e); aerr != nil {
		// The change already happened on the server; report it but keep
		// the result visible to the caller.
		h.log.Error("audit write", "action", e.Action, "err", aerr)
	}
	return nil
}

func (h *AccountHandler) writeAudit(ctx context.Context, e audit.Entry) error {
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return h.audit.Write(actx, e)
}

// CreateServerUser creates a local user.
func (h *AccountHandler) CreateServerUser(ctx context.Context, req *connect.Request[apiv1.CreateServerUserRequest]) (*connect.Response[apiv1.CreateServerUserResponse], error) {
	m := req.Msg
	id, err := parseID(m.GetServerId(), "server id")
	if err != nil {
		return nil, err
	}
	spec := accounts.CreateUserSpec{
		Name: m.GetName(), UID: m.Uid, Shell: m.GetShell(), Comment: m.GetComment(), Groups: m.GetGroups(),
		CreateHome: m.GetCreateHome(), Sudo: sudoFromProto(m.GetSudo()),
	}
	e := actorEntry(ctx, AuditUserCreate)
	e.TargetKind, e.TargetID = "server", id.String()
	e.Details["name"], e.Details["shell"], e.Details["groups"] = truncate(spec.Name, 40), truncate(spec.Shell, 80), spec.Groups
	e.Details["create_home"], e.Details["sudo"] = spec.CreateHome, spec.Sudo.String()
	if spec.UID != nil {
		e.Details["uid"] = *spec.UID
	}
	var created accounts.LocalUser
	err = h.userChange(ctx, &e, h.cfg.FreshMFAForUserChanges,
		func() error { return asInvalid(h.cfg.ValidateCreateUser(spec)) },
		func(auditID string) error {
			var err error
			created, err = accounts.Run(ctx, h.agent, id, h.meta(ctx, auditID), h.cfg.UserChangeTimeout.Duration, h.agent.Protocol().CreateUser(spec))
			if err != nil {
				return err
			}
			if spec.Sudo == accounts.SudoPassword || spec.Sudo == accounts.SudoNopasswd {
				// useradd has no sudo option: a second action writes the drop-in.
				if _, err := accounts.Run(ctx, h.agent, id, h.meta(ctx, auditID), h.cfg.UserChangeTimeout.Duration, h.agent.Protocol().SetSudo(spec.Name, spec.Sudo)); err != nil {
					e.Details["user_created"] = true
					return fmt.Errorf("user created, but setting sudo failed: %w", err)
				}
				created.Sudo = spec.Sudo
			}
			return nil
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.CreateServerUserResponse{User: userToProto(created, h.cfg)}), nil
}

// ModifyServerUser changes shell, comment, lock state or group membership.
func (h *AccountHandler) ModifyServerUser(ctx context.Context, req *connect.Request[apiv1.ModifyServerUserRequest]) (*connect.Response[apiv1.ModifyServerUserResponse], error) {
	m := req.Msg
	id, err := parseID(m.GetServerId(), "server id")
	if err != nil {
		return nil, err
	}
	spec := accounts.ModifyUserSpec{
		Name: m.GetName(), Shell: m.Shell, Comment: m.Comment, Locked: m.Locked,
		AddGroups: m.GetAddGroups(), RemoveGroups: m.GetRemoveGroups(),
	}
	e := actorEntry(ctx, AuditUserModify)
	e.TargetKind, e.TargetID = "server", id.String()
	e.Details["name"] = truncate(spec.Name, 40)
	if spec.Shell != nil {
		e.Details["shell"] = truncate(*spec.Shell, 80)
	}
	if spec.Comment != nil {
		e.Details["comment"] = truncate(*spec.Comment, 128)
	}
	if spec.Locked != nil {
		e.Details["locked"] = *spec.Locked
	}
	if len(spec.AddGroups) > 0 {
		e.Details["add_groups"] = spec.AddGroups
	}
	if len(spec.RemoveGroups) > 0 {
		e.Details["remove_groups"] = spec.RemoveGroups
	}
	var updated accounts.LocalUser
	err = h.userChange(ctx, &e, h.cfg.FreshMFAForUserChanges,
		func() error { return asInvalid(h.cfg.ValidateModifyUser(spec)) },
		func(auditID string) error {
			var err error
			updated, err = accounts.Run(ctx, h.agent, id, h.meta(ctx, auditID), h.cfg.UserChangeTimeout.Duration, h.agent.Protocol().ModifyUser(spec))
			return err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.ModifyServerUserResponse{User: userToProto(updated, h.cfg)}), nil
}

// DeleteServerUser deletes a local user. confirm_name must equal name and a
// fresh second factor is always required (SECURITY.md 4.6). Server-level key
// assignments, inline keys and the sync state of the user on this server are
// removed afterwards; cluster assignments stay.
func (h *AccountHandler) DeleteServerUser(ctx context.Context, req *connect.Request[apiv1.DeleteServerUserRequest]) (*connect.Response[apiv1.DeleteServerUserResponse], error) {
	m := req.Msg
	id, err := parseID(m.GetServerId(), "server id")
	if err != nil {
		return nil, err
	}
	name := m.GetName()
	e := actorEntry(ctx, AuditUserDelete)
	e.TargetKind, e.TargetID = "server", id.String()
	e.Details["name"], e.Details["confirm_name"], e.Details["remove_home"] = truncate(name, 40), truncate(m.GetConfirmName(), 40), m.GetRemoveHome()
	err = h.userChange(ctx, &e, true,
		func() error {
			if err := accounts.ValidateUnixName(name); err != nil {
				return invalidArg(err)
			}
			if m.GetConfirmName() != name {
				return invalidArg(errors.New("confirm_name does not match the user name"))
			}
			if h.cfg.IsProtectedUser(name) {
				return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("user %s is %w", name, accounts.ErrProtected))
			}
			return nil
		},
		func(auditID string) error {
			_, err := accounts.Run(ctx, h.agent, id, h.meta(ctx, auditID), h.cfg.UserChangeTimeout.Duration, h.agent.Protocol().DeleteUser(name, m.GetRemoveHome()))
			if err != nil {
				return err
			}
			if ferr := h.keys.ForgetServerUser(context.WithoutCancel(ctx), id, name); ferr != nil {
				h.log.Warn("forget key state of deleted user", "server_id", id, "user", name, "err", ferr)
				e.Details["key_state_cleanup"] = "failed"
			}
			return nil
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.DeleteServerUserResponse{}), nil
}

// SetServerSudo sets the managed sudo right of a user.
func (h *AccountHandler) SetServerSudo(ctx context.Context, req *connect.Request[apiv1.SetServerSudoRequest]) (*connect.Response[apiv1.SetServerSudoResponse], error) {
	m := req.Msg
	id, err := parseID(m.GetServerId(), "server id")
	if err != nil {
		return nil, err
	}
	name, mode := m.GetName(), sudoFromProto(m.GetMode())
	e := actorEntry(ctx, AuditUserSudo)
	e.TargetKind, e.TargetID = "server", id.String()
	e.Details["name"], e.Details["mode"] = truncate(name, 40), mode.String()
	err = h.userChange(ctx, &e, h.cfg.FreshMFAForUserChanges,
		func() error {
			if err := accounts.ValidateUnixName(name); err != nil {
				return invalidArg(err)
			}
			if mode == accounts.SudoUnspecified || !mode.Valid() {
				return invalidArg(errors.New("mode must be none, password or nopasswd"))
			}
			if h.cfg.IsProtectedUser(name) {
				return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("user %s is %w", name, accounts.ErrProtected))
			}
			return nil
		},
		func(auditID string) error {
			_, err := accounts.Run(ctx, h.agent, id, h.meta(ctx, auditID), h.cfg.UserChangeTimeout.Duration, h.agent.Protocol().SetSudo(name, mode))
			return err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&apiv1.SetServerSudoResponse{Mode: sudoToProto(mode)}), nil
}

// ListAuthorizedKeys returns observed and desired keys of a user.
func (h *AccountHandler) ListAuthorizedKeys(ctx context.Context, req *connect.Request[apiv1.ListAuthorizedKeysRequest]) (*connect.Response[apiv1.ListAuthorizedKeysResponse], error) {
	id, err := parseID(req.Msg.GetServerId(), "server id")
	if err != nil {
		return nil, err
	}
	user := req.Msg.GetUser()
	if err := accounts.ValidateUnixName(user); err != nil {
		return nil, invalidArg(err)
	}
	desired, last, err := h.keys.Desired(ctx, id, user)
	if err != nil {
		return nil, mapError(h.log, err)
	}
	ak, err := accounts.Run(ctx, h.agent, id, h.meta(ctx, ""), h.cfg.ActionTimeout.Duration, h.agent.Protocol().GetAuthorizedKeys(user))
	if err != nil {
		return nil, mapError(h.log, err)
	}
	resp := &apiv1.ListAuthorizedKeysResponse{Desired: desiredToProto(desired)}
	byFP := map[string]accounts.EffectiveKey{}
	for _, d := range desired {
		byFP[d.Fingerprint] = d
	}
	managed := observedKeys(ak.Managed, true)
	var unknown []string
	for _, k := range managed {
		if _, ok := byFP[k.GetFingerprint()]; !ok && k.GetFingerprint() != "" {
			unknown = append(unknown, k.GetFingerprint())
		}
	}
	lib, err := h.keys.KeysByFingerprint(ctx, unknown)
	if err != nil {
		return nil, mapError(h.log, err)
	}
	var managedFPs []string
	for _, k := range managed {
		fp := k.GetFingerprint()
		managedFPs = append(managedFPs, fp)
		if d, ok := byFP[fp]; ok {
			k.KeyName = d.Name
			if d.ID != uuid.Nil {
				k.KeyId = d.ID.String()
			}
		} else if l, ok := lib[fp]; ok {
			k.KeyId, k.KeyName = l.ID.String(), l.Name
		}
	}
	resp.Managed = managed
	resp.Foreign = observedKeys(ak.Foreign, false)
	sort.Strings(managedFPs)
	resp.InSync = slices.Equal(managedFPs, accounts.Fingerprints(desired)) || (len(managedFPs) == 0 && len(desired) == 0)
	if last != nil {
		resp.LastSyncedAt = timestamppb.New(last.SyncedAt)
	}
	return connect.NewResponse(resp), nil
}

// SetAuthorizedKeys replaces the server-level keys of a user and pushes the
// effective keys (audited by accounts.Library).
func (h *AccountHandler) SetAuthorizedKeys(ctx context.Context, req *connect.Request[apiv1.SetAuthorizedKeysRequest]) (*connect.Response[apiv1.SetAuthorizedKeysResponse], error) {
	m := req.Msg
	if err := authorizeAdminFreshMFA(ctx, h.now(), h.cfg.FreshMFAWindow.Duration); err != nil {
		e := actorEntry(ctx, accounts.AuditAuthorizedSet)
		e.TargetKind, e.TargetID = "server", validIDOrEmpty(m.GetServerId())
		e.Result, e.Error = audit.ResultDenied, errorMessage(err)
		if aerr := h.writeAudit(ctx, e); aerr != nil {
			h.log.Error("audit write", "action", e.Action, "err", aerr)
			return nil, connect.NewError(connect.CodeInternal, errors.New("audit failed"))
		}
		return nil, err
	}
	id, err := parseID(m.GetServerId(), "server id")
	if err != nil {
		return nil, err
	}
	if len(m.GetKeyIds()) > h.cfg.MaxKeysPerUser {
		return nil, invalidArg(errors.New("too many key ids"))
	}
	keyIDs := make([]uuid.UUID, 0, len(m.GetKeyIds()))
	for _, s := range m.GetKeyIds() {
		kid, err := parseID(s, "key id")
		if err != nil {
			return nil, err
		}
		keyIDs = append(keyIDs, kid)
	}
	res, err := h.keys.SetServerKeys(ctx, actor(ctx), id, m.GetUser(), keyIDs, m.GetInlineKeys())
	if err != nil {
		return nil, mapError(h.log, err)
	}
	return connect.NewResponse(&apiv1.SetAuthorizedKeysResponse{
		Desired: desiredToProto(res.Desired), Applied: res.Applied, Error: res.Error,
	}), nil
}

// observedKeys converts agent entries. Foreign entries never carry the full
// line.
func observedKeys(in []accounts.ObservedKey, withLine bool) []*apiv1.AuthorizedKey {
	out := make([]*apiv1.AuthorizedKey, 0, len(in))
	for _, k := range in {
		ak := &apiv1.AuthorizedKey{Fingerprint: k.Fingerprint, Type: truncate(k.Type, 64), Comment: truncate(k.Comment, accounts.MaxCommentBytes)}
		if k.Line != "" {
			if typ, fp, c, err := accounts.FingerprintOfLine(k.Line); err == nil {
				ak.Type, ak.Fingerprint, ak.Comment = typ, fp, c
				if withLine {
					ak.PublicKey = k.Line
				}
			}
		}
		out = append(out, ak)
	}
	return out
}

// asInvalid wraps validation errors as InvalidArgument (nil stays nil).
func asInvalid(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, accounts.ErrProtected) {
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return invalidArg(err)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
