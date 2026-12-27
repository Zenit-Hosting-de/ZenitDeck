package accountsapi

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/accounts"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

var errMissingTarget = errors.New("target must be a server_id or a logical_cluster_id")

// Library is the part of *accounts.Library used by LibraryHandler.
type Library interface {
	ListKeys(ctx context.Context, owner uuid.NullUUID, includeExpired bool) ([]accounts.KeyView, error)
	GetKey(ctx context.Context, id uuid.UUID) (sqlc.SshKey, error)
	CreateKey(ctx context.Context, a accounts.Actor, in accounts.CreateKeyInput) (sqlc.SshKey, error)
	UpdateKey(ctx context.Context, a accounts.Actor, in accounts.UpdateKeyInput) (sqlc.SshKey, []uuid.UUID, error)
	DeleteKey(ctx context.Context, a accounts.Actor, id uuid.UUID, noSync bool) ([]uuid.UUID, error)
	ListAssignments(ctx context.Context, f accounts.AssignmentFilter) ([]sqlc.ListSSHKeyAssignmentsFilteredRow, error)
	Assign(ctx context.Context, a accounts.Actor, keyID uuid.UUID, t accounts.Target, user string, noSync bool) (sqlc.CreateSSHKeyAssignmentRow, uuid.UUID, error)
	Unassign(ctx context.Context, a accounts.Actor, keyID uuid.UUID, t accounts.Target, user string, noSync bool) (uuid.UUID, error)
	Sync(ctx context.Context, a accounts.Actor, t accounts.Target, users []string) (uuid.UUID, error)
}

var _ Library = (*accounts.Library)(nil)

type auditWriter interface {
	WriteAudit(ctx context.Context, e audit.Entry) error
}

// LibraryHandler implements apiv1connect.SSHKeyLibraryServiceHandler. Audit
// entries are written by accounts.Library (atomically with the change).
type LibraryHandler struct {
	lib    Library
	audit  auditWriter
	window time.Duration
	log    *slog.Logger
	now    func() time.Time
}

var _ apiv1connect.SSHKeyLibraryServiceHandler = (*LibraryHandler)(nil)

// NewLibraryHandler returns the handler.
func NewLibraryHandler(lib Library, log *slog.Logger) (*LibraryHandler, error) {
	if lib == nil {
		return nil, errors.New("accountsapi: missing dependency")
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	window := accounts.DefaultConfig().FreshMFAWindow.Duration
	if cp, ok := lib.(interface{ Config() accounts.Config }); ok {
		cfg := cp.Config()
		if err := cfg.Validate(); err != nil {
			return nil, err
		}
		window = cfg.FreshMFAWindow.Duration
	}
	var al auditWriter
	if aw, ok := lib.(auditWriter); ok {
		al = aw
	}
	return &LibraryHandler{lib: lib, audit: al, window: window, log: log.With("component", "accountsapi"), now: time.Now}, nil
}

func targetAuditInfo(t *apiv1.SSHKeyTarget) (kind, id string) {
	switch v := t.GetTarget().(type) {
	case *apiv1.SSHKeyTarget_ServerId:
		return "server", validIDOrEmpty(v.ServerId)
	case *apiv1.SSHKeyTarget_LogicalClusterId:
		return "logical_cluster", validIDOrEmpty(v.LogicalClusterId)
	}
	return "", ""
}

func (h *LibraryHandler) authorizeMutation(ctx context.Context, action, targetKind, targetID string) error {
	if err := authorizeAdminFreshMFA(ctx, h.now(), h.window); err != nil {
		if h.audit != nil {
			e := actorEntry(ctx, action)
			e.TargetKind, e.TargetID = targetKind, targetID
			e.Result, e.Error = audit.ResultDenied, errorMessage(err)
			actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			aerr := h.audit.WriteAudit(actx, e)
			cancel()
			if aerr != nil {
				h.log.Error("audit write", "action", action, "err", aerr)
				return connect.NewError(connect.CodeInternal, errors.New("audit failed"))
			}
		}
		return err
	}
	return nil
}

// ListKeys lists the library.
func (h *LibraryHandler) ListKeys(ctx context.Context, req *connect.Request[apiv1.ListSSHKeysRequest]) (*connect.Response[apiv1.ListSSHKeysResponse], error) {
	owner, err := parseOptionalID(req.Msg.GetOwnerUserId(), "owner user id")
	if err != nil {
		return nil, err
	}
	keys, err := h.lib.ListKeys(ctx, owner, req.Msg.GetIncludeExpired())
	if err != nil {
		return nil, mapError(h.log, err)
	}
	now := h.now()
	out := make([]*apiv1.SSHKey, 0, len(keys))
	for _, k := range keys {
		out = append(out, keyToProto(k.SshKey, k.OwnerUsername, k.AssignmentCount, now))
	}
	return connect.NewResponse(&apiv1.ListSSHKeysResponse{Keys: out}), nil
}

// CreateKey adds a public key to the library.
func (h *LibraryHandler) CreateKey(ctx context.Context, req *connect.Request[apiv1.CreateSSHKeyRequest]) (*connect.Response[apiv1.CreateSSHKeyResponse], error) {
	if err := h.authorizeMutation(ctx, accounts.AuditKeyCreate, "ssh_key", ""); err != nil {
		return nil, err
	}
	m := req.Msg
	in := accounts.CreateKeyInput{Name: m.GetName(), PublicKey: m.GetPublicKey(), Comment: m.GetComment()}
	if m.GetOwnerUserId() != "" {
		id, err := uuid.Parse(m.GetOwnerUserId())
		if err != nil {
			// Let the library audit the failed attempt with a clear error.
			id = uuid.Nil
		}
		in.Owner = uuid.NullUUID{UUID: id, Valid: true}
	}
	if m.GetExpiresAt() != nil {
		if err := m.GetExpiresAt().CheckValid(); err != nil {
			return nil, invalidArg(errors.New("invalid expires_at"))
		}
		t := m.GetExpiresAt().AsTime()
		in.ExpiresAt = &t
	}
	k, err := h.lib.CreateKey(ctx, actor(ctx), in)
	if err != nil {
		return nil, mapError(h.log, err)
	}
	return connect.NewResponse(&apiv1.CreateSSHKeyResponse{Key: h.view(ctx, k)}), nil
}

// UpdateKey changes name, owner, comment or expiry.
func (h *LibraryHandler) UpdateKey(ctx context.Context, req *connect.Request[apiv1.UpdateSSHKeyRequest]) (*connect.Response[apiv1.UpdateSSHKeyResponse], error) {
	m := req.Msg
	if err := h.authorizeMutation(ctx, accounts.AuditKeyUpdate, "ssh_key", validIDOrEmpty(m.GetId())); err != nil {
		return nil, err
	}
	id, err := parseID(m.GetId(), "key id")
	if err != nil {
		return nil, err
	}
	in := accounts.UpdateKeyInput{ID: id, Name: m.Name, Comment: m.Comment, ClearExpiry: m.GetClearExpiry(), NoSync: m.GetNoSync()}
	if m.OwnerUserId != nil {
		owner, err := parseOptionalID(m.GetOwnerUserId(), "owner user id")
		if err != nil {
			return nil, err
		}
		in.Owner = &owner
	}
	if m.GetExpiresAt() != nil {
		if err := m.GetExpiresAt().CheckValid(); err != nil {
			return nil, invalidArg(errors.New("invalid expires_at"))
		}
		t := m.GetExpiresAt().AsTime()
		in.ExpiresAt = &t
	}
	k, jobIDs, err := h.lib.UpdateKey(ctx, actor(ctx), in)
	if err != nil {
		return nil, mapError(h.log, err)
	}
	return connect.NewResponse(&apiv1.UpdateSSHKeyResponse{Key: h.view(ctx, k), JobIds: idStrings(jobIDs)}), nil
}

// DeleteKey removes a key and its assignments.
func (h *LibraryHandler) DeleteKey(ctx context.Context, req *connect.Request[apiv1.DeleteSSHKeyRequest]) (*connect.Response[apiv1.DeleteSSHKeyResponse], error) {
	if err := h.authorizeMutation(ctx, accounts.AuditKeyDelete, "ssh_key", validIDOrEmpty(req.Msg.GetId())); err != nil {
		return nil, err
	}
	id, err := parseID(req.Msg.GetId(), "key id")
	if err != nil {
		return nil, err
	}
	jobIDs, err := h.lib.DeleteKey(ctx, actor(ctx), id, req.Msg.GetNoSync())
	if err != nil {
		return nil, mapError(h.log, err)
	}
	return connect.NewResponse(&apiv1.DeleteSSHKeyResponse{JobIds: idStrings(jobIDs)}), nil
}

// ListAssignments lists assignments.
func (h *LibraryHandler) ListAssignments(ctx context.Context, req *connect.Request[apiv1.ListSSHKeyAssignmentsRequest]) (*connect.Response[apiv1.ListSSHKeyAssignmentsResponse], error) {
	m := req.Msg
	var f accounts.AssignmentFilter
	if m.GetKeyId() != "" {
		id, err := parseID(m.GetKeyId(), "key id")
		if err != nil {
			return nil, err
		}
		f.KeyID = id
	}
	t, err := targetFromProto(m.GetTarget(), false)
	if err != nil {
		return nil, err
	}
	f.Target, f.UnixUser = t, m.GetUnixUser()
	rows, err := h.lib.ListAssignments(ctx, f)
	if err != nil {
		return nil, mapError(h.log, err)
	}
	now := h.now()
	out := make([]*apiv1.SSHKeyAssignment, 0, len(rows))
	for _, r := range rows {
		out = append(out, assignmentToProto(r, now))
	}
	return connect.NewResponse(&apiv1.ListSSHKeyAssignmentsResponse{Assignments: out}), nil
}

// AssignKey assigns a key to a unix user on a server or logical cluster.
func (h *LibraryHandler) AssignKey(ctx context.Context, req *connect.Request[apiv1.AssignSSHKeyRequest]) (*connect.Response[apiv1.AssignSSHKeyResponse], error) {
	m := req.Msg
	tk, tid := targetAuditInfo(m.GetTarget())
	if err := h.authorizeMutation(ctx, accounts.AuditKeyAssign, tk, tid); err != nil {
		return nil, err
	}
	keyID, err := parseID(m.GetKeyId(), "key id")
	if err != nil {
		return nil, err
	}
	t, err := targetFromProto(m.GetTarget(), true)
	if err != nil {
		return nil, err
	}
	row, jobID, err := h.lib.Assign(ctx, actor(ctx), keyID, t, m.GetUnixUser(), m.GetNoSync())
	if err != nil {
		return nil, mapError(h.log, err)
	}
	a := &apiv1.SSHKeyAssignment{
		KeyId: row.KeyID.String(), Target: targetToProto(row.TargetKind, row.TargetID), UnixUser: row.UnixUser,
		CreatedBy: row.CreatedBy,
	}
	if k, err := h.lib.GetKey(ctx, keyID); err == nil {
		a.KeyName, a.Fingerprint = k.Name, k.Fingerprint
	}
	return connect.NewResponse(&apiv1.AssignSSHKeyResponse{Assignment: a, JobId: jobIDString(jobID)}), nil
}

// UnassignKey removes an assignment.
func (h *LibraryHandler) UnassignKey(ctx context.Context, req *connect.Request[apiv1.UnassignSSHKeyRequest]) (*connect.Response[apiv1.UnassignSSHKeyResponse], error) {
	m := req.Msg
	tk, tid := targetAuditInfo(m.GetTarget())
	if err := h.authorizeMutation(ctx, accounts.AuditKeyUnassign, tk, tid); err != nil {
		return nil, err
	}
	keyID, err := parseID(m.GetKeyId(), "key id")
	if err != nil {
		return nil, err
	}
	t, err := targetFromProto(m.GetTarget(), true)
	if err != nil {
		return nil, err
	}
	jobID, err := h.lib.Unassign(ctx, actor(ctx), keyID, t, m.GetUnixUser(), m.GetNoSync())
	if err != nil {
		return nil, mapError(h.log, err)
	}
	return connect.NewResponse(&apiv1.UnassignSSHKeyResponse{JobId: jobIDString(jobID)}), nil
}

// Sync starts a sync job for a target.
func (h *LibraryHandler) Sync(ctx context.Context, req *connect.Request[apiv1.SyncSSHKeysRequest]) (*connect.Response[apiv1.SyncSSHKeysResponse], error) {
	tk, tid := targetAuditInfo(req.Msg.GetTarget())
	if err := h.authorizeMutation(ctx, accounts.AuditKeySync, tk, tid); err != nil {
		return nil, err
	}
	t, err := targetFromProto(req.Msg.GetTarget(), true)
	if err != nil {
		return nil, err
	}
	jobID, err := h.lib.Sync(ctx, actor(ctx), t, req.Msg.GetUnixUsers())
	if err != nil {
		return nil, mapError(h.log, err)
	}
	return connect.NewResponse(&apiv1.SyncSSHKeysResponse{JobId: jobID.String()}), nil
}

// view returns the key with owner name and assignment count (best effort).
func (h *LibraryHandler) view(ctx context.Context, k sqlc.SshKey) *apiv1.SSHKey {
	keys, err := h.lib.ListKeys(ctx, k.OwnerUserID, true)
	if err == nil {
		for _, v := range keys {
			if v.ID == k.ID {
				return keyToProto(v.SshKey, v.OwnerUsername, v.AssignmentCount, h.now())
			}
		}
	}
	return keyToProto(k, "", 0, h.now())
}
