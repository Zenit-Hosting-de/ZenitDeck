package accounts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// Audit actions written by the package.
const (
	AuditKeyCreate     = "ssh_key.create"
	AuditKeyUpdate     = "ssh_key.update"
	AuditKeyDelete     = "ssh_key.delete"
	AuditKeyAssign     = "ssh_key.assign"
	AuditKeyUnassign   = "ssh_key.unassign"
	AuditKeySync       = "ssh_key.sync"
	AuditKeyExpired    = "ssh_key.expired"
	AuditAuthorizedSet = "server_user.authorized_keys.set"
)

// Errors of the library (mapped to API codes by panel/internal/accountsapi).
var (
	ErrNotFound      = errors.New("not found")
	ErrAlreadyExists = errors.New("already exists")
	ErrPrecondition  = errors.New("precondition failed")
)

// InvalidError is a validation error of a request parameter.
type InvalidError struct{ Err error }

func (e *InvalidError) Error() string { return e.Err.Error() }
func (e *InvalidError) Unwrap() error { return e.Err }

func invalid(format string, args ...any) error {
	return &InvalidError{Err: fmt.Errorf(format, args...)}
}

// Actor is the acting user of a library call.
type Actor struct {
	UserID   uuid.UUID
	Username string
	IP       string
}

func (a Actor) entry(action string) audit.Entry {
	return audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: a.UserID, Valid: a.UserID != uuid.Nil},
		Actor:       a.Username, IP: a.IP, Action: action, Result: audit.ResultOK,
		Details: map[string]any{},
	}
}

// Pool is the database pool (*pgxpool.Pool).
type Pool interface {
	sqlc.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Auditor writes audit entries (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
	WriteTx(ctx context.Context, tx pgx.Tx, e audit.Entry) error
}

var _ Auditor = (*audit.Logger)(nil)

// Enqueuer enqueues jobs (*jobs.Engine).
type Enqueuer interface {
	Enqueue(ctx context.Context, db sqlc.DBTX, kind string, payload any, o jobs.EnqueueOptions) (jobs.Record, error)
}

var _ Enqueuer = (*jobs.Engine)(nil)

// Library manages the key library, assignments and inline keys.
type Library struct {
	pool   Pool
	q      *sqlc.Queries
	audit  Auditor
	jobs   Enqueuer
	syncer *Syncer
	cfg    Config
	log    *slog.Logger
	now    func() time.Time
}

// NewLibrary creates the library service. syncer may be nil (SetServerKeys
// then only stores the keys).
func NewLibrary(pool Pool, al Auditor, eq Enqueuer, syncer *Syncer, cfg Config, log *slog.Logger) (*Library, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if pool == nil || al == nil || eq == nil {
		return nil, errors.New("accounts: missing dependency")
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Library{pool: pool, q: sqlc.New(pool), audit: al, jobs: eq, syncer: syncer, cfg: cfg,
		log: log.With("component", "accounts"), now: time.Now}, nil
}

// SetClock replaces the clock (tests).
func (l *Library) SetClock(now func() time.Time) { l.now = now }

// Config returns the configuration.
func (l *Library) Config() Config { return l.cfg }

// WriteAudit writes an audit entry through the library's auditor (used by
// accountsapi.LibraryHandler for denied step-up checks without changing its
// constructor signature).
func (l *Library) WriteAudit(ctx context.Context, e audit.Entry) error {
	return l.audit.Write(ctx, e)
}

// audited runs fn in a transaction and commits the audit entry with it. On
// failure the entry is written with the error result in its own transaction.
func (l *Library) audited(ctx context.Context, e *audit.Entry, fn func(q *sqlc.Queries, tx pgx.Tx) error) error {
	err := pgx.BeginFunc(ctx, l.pool, func(tx pgx.Tx) error {
		if err := fn(sqlc.New(tx), tx); err != nil {
			return err
		}
		e.Result = audit.ResultOK
		return l.audit.WriteTx(ctx, tx, *e)
	})
	if err != nil {
		e.Result, e.Error = audit.ResultError, cleanMsg(err.Error(), 1000)
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if aerr := l.audit.Write(actx, *e); aerr != nil {
			l.log.Error("audit write", "action", e.Action, "err", aerr)
		}
	}
	return err
}

// ------------------------------------------------------------------ library

var keyNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@ -]{0,63}$`)

// ValidateKeyName checks a library key name.
func ValidateKeyName(n string) error {
	if !keyNameRe.MatchString(n) {
		return invalid("invalid key name: must match ^[A-Za-z0-9][A-Za-z0-9._@ -]{0,63}$")
	}
	return nil
}

// KeyView is a library key with owner name and assignment count.
type KeyView struct {
	sqlc.SshKey
	OwnerUsername   string
	AssignmentCount int
}

// ListKeys lists the library.
func (l *Library) ListKeys(ctx context.Context, owner uuid.NullUUID, includeExpired bool) ([]KeyView, error) {
	rows, err := l.q.ListSSHKeysWithOwner(ctx, sqlc.ListSSHKeysWithOwnerParams{
		OwnerUserID: owner, IncludeExpired: includeExpired, Now: l.now(),
	})
	if err != nil {
		return nil, err
	}
	out := make([]KeyView, 0, len(rows))
	for _, r := range rows {
		out = append(out, KeyView{SshKey: sqlc.SshKey{
			ID: r.ID, Name: r.Name, OwnerUserID: r.OwnerUserID, Type: r.Type, PublicKey: r.PublicKey,
			Fingerprint: r.Fingerprint, Bits: r.Bits, Comment: r.Comment, ExpiresAt: r.ExpiresAt,
			ExpiryProcessedAt: r.ExpiryProcessedAt, CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		}, OwnerUsername: r.OwnerUsername, AssignmentCount: int(r.AssignmentCount)})
	}
	return out, nil
}

// GetKey returns a library key.
func (l *Library) GetKey(ctx context.Context, id uuid.UUID) (sqlc.SshKey, error) {
	k, err := l.q.GetSSHKey(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return k, fmt.Errorf("key %w", ErrNotFound)
	}
	return k, err
}

// KeysByFingerprint returns the library keys with the given fingerprints.
func (l *Library) KeysByFingerprint(ctx context.Context, fps []string) (map[string]sqlc.SshKey, error) {
	out := map[string]sqlc.SshKey{}
	for _, fp := range fps {
		if _, done := out[fp]; done {
			continue
		}
		k, err := l.q.GetSSHKeyByFingerprint(ctx, fp)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[fp] = k
	}
	return out, nil
}

// CreateKeyInput is the input of CreateKey.
type CreateKeyInput struct {
	Name      string
	Owner     uuid.NullUUID
	PublicKey string
	ExpiresAt *time.Time
	// Comment overrides the comment of the line when non-empty.
	Comment string
}

// CreateKey validates and stores a public key.
func (l *Library) CreateKey(ctx context.Context, a Actor, in CreateKeyInput) (sqlc.SshKey, error) {
	e := a.entry(AuditKeyCreate)
	e.TargetKind = "ssh_key"
	e.Details["name"] = truncate(in.Name, 80)
	var created sqlc.SshKey
	err := l.audited(ctx, &e, func(q *sqlc.Queries, _ pgx.Tx) error {
		if err := ValidateKeyName(in.Name); err != nil {
			return err
		}
		pk, err := ParsePublicKey(in.PublicKey, l.cfg.KeyPolicy())
		if err != nil {
			return &InvalidError{Err: err}
		}
		e.Details["fingerprint"], e.Details["type"], e.Details["bits"] = pk.Fingerprint, pk.Type, pk.Bits
		if in.Comment != "" {
			c, err := NormalizeComment(in.Comment)
			if err != nil {
				return &InvalidError{Err: err}
			}
			pk.Comment = c
		}
		if in.ExpiresAt != nil {
			if !in.ExpiresAt.After(l.now()) {
				return invalid("expires_at must be in the future")
			}
			e.Details["expires_at"] = in.ExpiresAt.UTC().Format(time.RFC3339)
		}
		if in.Owner.Valid {
			e.Details["owner_user_id"] = in.Owner.UUID.String()
			ok, err := q.SSHKeyOwnerExists(ctx, in.Owner.UUID)
			if err != nil {
				return err
			}
			if !ok {
				return invalid("owner user does not exist")
			}
		}
		id, err := uuid.NewV7()
		if err != nil {
			return err
		}
		e.TargetID = id.String()
		created, err = q.CreateSSHKey(ctx, sqlc.CreateSSHKeyParams{
			ID: id, Name: in.Name, OwnerUserID: in.Owner, Type: pk.Type, PublicKey: pk.Key(),
			Fingerprint: pk.Fingerprint, Bits: int32(pk.Bits), Comment: pk.Comment, ExpiresAt: utcPtr(in.ExpiresAt),
			CreatedBy: a.Username,
		})
		return mapUnique(err)
	})
	return created, err
}

// UpdateKeyInput is the input of UpdateKey (nil = unchanged).
type UpdateKeyInput struct {
	ID          uuid.UUID
	Name        *string
	Owner       *uuid.NullUUID
	Comment     *string
	ExpiresAt   *time.Time
	ClearExpiry bool
	NoSync      bool
}

// UpdateKey changes name, owner, comment or expiry. A changed comment or
// expiry starts a sync of the affected targets (unless NoSync or AutoSync off).
func (l *Library) UpdateKey(ctx context.Context, a Actor, in UpdateKeyInput) (sqlc.SshKey, []uuid.UUID, error) {
	e := a.entry(AuditKeyUpdate)
	e.TargetKind, e.TargetID = "ssh_key", in.ID.String()
	var (
		updated sqlc.SshKey
		jobIDs  []uuid.UUID
	)
	err := l.audited(ctx, &e, func(q *sqlc.Queries, tx pgx.Tx) error {
		cur, err := q.GetSSHKey(ctx, in.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("key %w", ErrNotFound)
		}
		if err != nil {
			return err
		}
		e.Details["fingerprint"] = cur.Fingerprint
		p := sqlc.UpdateSSHKeyParams{ID: cur.ID, Name: cur.Name, OwnerUserID: cur.OwnerUserID, Comment: cur.Comment, ExpiresAt: cur.ExpiresAt}
		if in.Name != nil {
			if err := ValidateKeyName(*in.Name); err != nil {
				return err
			}
			p.Name = *in.Name
			e.Details["name"] = *in.Name
		}
		if in.Owner != nil {
			if in.Owner.Valid {
				ok, err := q.SSHKeyOwnerExists(ctx, in.Owner.UUID)
				if err != nil {
					return err
				}
				if !ok {
					return invalid("owner user does not exist")
				}
				e.Details["owner_user_id"] = in.Owner.UUID.String()
			} else {
				e.Details["owner_user_id"] = ""
			}
			p.OwnerUserID = *in.Owner
		}
		if in.Comment != nil {
			c, err := NormalizeComment(*in.Comment)
			if err != nil {
				return &InvalidError{Err: err}
			}
			p.Comment = c
			e.Details["comment"] = c
		}
		switch {
		case in.ClearExpiry && in.ExpiresAt != nil:
			return invalid("expires_at and clear_expiry are mutually exclusive")
		case in.ClearExpiry:
			p.ExpiresAt = nil
			e.Details["expires_at"] = ""
		case in.ExpiresAt != nil:
			p.ExpiresAt = utcPtr(in.ExpiresAt)
			e.Details["expires_at"] = in.ExpiresAt.UTC().Format(time.RFC3339)
		}
		updated, err = q.UpdateSSHKey(ctx, p)
		if err != nil {
			return mapUnique(err)
		}
		changed := cur.Comment != updated.Comment || !timePtrEqual(cur.ExpiresAt, updated.ExpiresAt)
		if changed && l.cfg.AutoSync && !in.NoSync {
			jobIDs, err = l.enqueueForKeys(ctx, q, tx, a, []uuid.UUID{cur.ID}, "key.update")
			if err != nil {
				return err
			}
			e.Details["sync_jobs"] = idStrings(jobIDs)
		}
		return nil
	})
	return updated, jobIDs, err
}

// DeleteKey removes a key and its assignments and syncs the affected targets.
func (l *Library) DeleteKey(ctx context.Context, a Actor, id uuid.UUID, noSync bool) ([]uuid.UUID, error) {
	e := a.entry(AuditKeyDelete)
	e.TargetKind, e.TargetID = "ssh_key", id.String()
	var jobIDs []uuid.UUID
	err := l.audited(ctx, &e, func(q *sqlc.Queries, tx pgx.Tx) error {
		cur, err := q.GetSSHKey(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("key %w", ErrNotFound)
		}
		if err != nil {
			return err
		}
		e.Details["name"], e.Details["fingerprint"] = cur.Name, cur.Fingerprint
		targets, err := q.ListSSHKeyAssignmentTargets(ctx, []uuid.UUID{id})
		if err != nil {
			return err
		}
		if _, err := q.DeleteSSHKey(ctx, id); err != nil {
			return err
		}
		e.Details["assignments"] = len(targets)
		if l.cfg.AutoSync && !noSync {
			jobIDs, err = l.enqueueTargets(ctx, tx, a, targets, "key.delete")
			if err != nil {
				return err
			}
			e.Details["sync_jobs"] = idStrings(jobIDs)
		}
		return nil
	})
	return jobIDs, err
}

// ------------------------------------------------------------------ assignments

// Target is an assignment or sync target.
type Target struct {
	Kind string
	ID   uuid.UUID
}

// Validate checks the target.
func (t Target) Validate() error {
	if (t.Kind != TargetServer && t.Kind != TargetCluster) || t.ID == uuid.Nil {
		return invalid("target must be a server or a logical cluster")
	}
	return nil
}

func (t Target) auditKind() string {
	if t.Kind == TargetCluster {
		return "logical_cluster"
	}
	return "server"
}

// AssignmentFilter filters ListAssignments (zero values = no filter).
type AssignmentFilter struct {
	KeyID    uuid.UUID
	Target   Target
	UnixUser string
}

// ListAssignments lists assignments.
func (l *Library) ListAssignments(ctx context.Context, f AssignmentFilter) ([]sqlc.ListSSHKeyAssignmentsFilteredRow, error) {
	p := sqlc.ListSSHKeyAssignmentsFilteredParams{
		KeyID:    uuid.NullUUID{UUID: f.KeyID, Valid: f.KeyID != uuid.Nil},
		UnixUser: textOrNull(f.UnixUser),
		MaxRows:  int32(l.cfg.MaxListAssignments),
	}
	if f.UnixUser != "" {
		if err := ValidateUnixName(f.UnixUser); err != nil {
			return nil, &InvalidError{Err: err}
		}
	}
	if f.Target.Kind != "" {
		if err := f.Target.Validate(); err != nil {
			return nil, err
		}
		p.TargetKind = textOrNull(f.Target.Kind)
		p.TargetID = uuid.NullUUID{UUID: f.Target.ID, Valid: true}
	}
	return l.q.ListSSHKeyAssignmentsFiltered(ctx, p)
}

// Assign assigns a key to a unix user on a target and syncs the target.
func (l *Library) Assign(ctx context.Context, a Actor, keyID uuid.UUID, t Target, user string, noSync bool) (sqlc.CreateSSHKeyAssignmentRow, uuid.UUID, error) {
	e := a.entry(AuditKeyAssign)
	e.TargetKind, e.TargetID = t.auditKind(), t.ID.String()
	e.Details["key_id"], e.Details["unix_user"] = keyID.String(), truncate(user, 40)
	var (
		row   sqlc.CreateSSHKeyAssignmentRow
		jobID uuid.UUID
	)
	err := l.audited(ctx, &e, func(q *sqlc.Queries, tx pgx.Tx) error {
		if err := t.Validate(); err != nil {
			return err
		}
		if err := ValidateUnixName(user); err != nil {
			return &InvalidError{Err: err}
		}
		if l.cfg.IsProtectedUser(user) {
			return fmt.Errorf("%w: user %q is %w", ErrPrecondition, user, ErrProtected)
		}
		k, err := q.GetSSHKey(ctx, keyID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("key %w", ErrNotFound)
		}
		if err != nil {
			return err
		}
		e.Details["fingerprint"] = k.Fingerprint
		if k.ExpiresAt != nil && !k.ExpiresAt.After(l.now()) {
			return fmt.Errorf("%w: the key is expired", ErrPrecondition)
		}
		if err := l.checkTarget(ctx, q, t); err != nil {
			return err
		}
		row, err = q.CreateSSHKeyAssignment(ctx, sqlc.CreateSSHKeyAssignmentParams{
			KeyID: keyID, TargetKind: t.Kind, TargetID: t.ID, UnixUser: user, CreatedBy: a.Username,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("assignment %w", ErrAlreadyExists)
		}
		if err != nil {
			return mapUnique(err)
		}
		if l.cfg.AutoSync && !noSync {
			jobID, err = l.enqueueSync(ctx, tx, a, SyncPayload{TargetKind: t.Kind, TargetID: t.ID, UnixUsers: []string{user}, Reason: "assign"})
			if err != nil {
				return err
			}
			e.Details["sync_job"] = jobID.String()
		}
		return nil
	})
	return row, jobID, err
}

// Unassign removes an assignment and syncs the target.
func (l *Library) Unassign(ctx context.Context, a Actor, keyID uuid.UUID, t Target, user string, noSync bool) (uuid.UUID, error) {
	e := a.entry(AuditKeyUnassign)
	e.TargetKind, e.TargetID = t.auditKind(), t.ID.String()
	e.Details["key_id"], e.Details["unix_user"] = keyID.String(), truncate(user, 40)
	var jobID uuid.UUID
	err := l.audited(ctx, &e, func(q *sqlc.Queries, tx pgx.Tx) error {
		if err := t.Validate(); err != nil {
			return err
		}
		if err := ValidateUnixName(user); err != nil {
			return &InvalidError{Err: err}
		}
		n, err := q.DeleteSSHKeyAssignment(ctx, sqlc.DeleteSSHKeyAssignmentParams{KeyID: keyID, TargetKind: t.Kind, TargetID: t.ID, UnixUser: user})
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("assignment %w", ErrNotFound)
		}
		if l.cfg.AutoSync && !noSync {
			jobID, err = l.enqueueSync(ctx, tx, a, SyncPayload{TargetKind: t.Kind, TargetID: t.ID, UnixUsers: []string{user}, Reason: "unassign"})
			if err != nil {
				return err
			}
			e.Details["sync_job"] = jobID.String()
		}
		return nil
	})
	return jobID, err
}

// Sync starts a sync job for a target.
func (l *Library) Sync(ctx context.Context, a Actor, t Target, users []string) (uuid.UUID, error) {
	e := a.entry(AuditKeySync)
	e.TargetKind, e.TargetID = t.auditKind(), t.ID.String()
	if len(users) > 0 {
		e.Details["unix_users"] = users
	}
	var jobID uuid.UUID
	err := l.audited(ctx, &e, func(q *sqlc.Queries, tx pgx.Tx) error {
		if err := t.Validate(); err != nil {
			return err
		}
		p := SyncPayload{TargetKind: t.Kind, TargetID: t.ID, UnixUsers: dedupe(users), Reason: "manual"}
		if err := p.Validate(); err != nil {
			return &InvalidError{Err: err}
		}
		if err := l.checkTarget(ctx, q, t); err != nil {
			return err
		}
		var err error
		jobID, err = l.enqueueSync(ctx, tx, a, p)
		if err != nil {
			return err
		}
		e.Details["job_id"] = jobID.String()
		return nil
	})
	return jobID, err
}

// ------------------------------------------------------------------ server keys

// SetServerKeysResult is the result of SetServerKeys.
type SetServerKeysResult struct {
	Desired []EffectiveKey
	Applied bool
	Error   string
}

// SetServerKeys replaces the server-level library assignments and the inline
// keys of user on a server, then pushes the effective keys to the server.
func (l *Library) SetServerKeys(ctx context.Context, a Actor, serverID uuid.UUID, user string, keyIDs []uuid.UUID, inlineLines []string) (SetServerKeysResult, error) {
	e := a.entry(AuditAuthorizedSet)
	e.TargetKind, e.TargetID = "server", serverID.String()
	auditID := uuid.NewString()
	e.Details["unix_user"], e.Details["audit_id"] = truncate(user, 40), auditID
	var (
		res        SetServerKeysResult
		serverName string
	)
	err := l.audited(ctx, &e, func(q *sqlc.Queries, _ pgx.Tx) error {
		if err := ValidateUnixName(user); err != nil {
			return &InvalidError{Err: err}
		}
		if l.cfg.IsProtectedUser(user) {
			return fmt.Errorf("%w: user %q is %w", ErrPrecondition, user, ErrProtected)
		}
		keyIDs = dedupeIDs(keyIDs)
		if len(inlineLines) > l.cfg.MaxInlineKeys {
			return invalid("at most %d inline keys allowed", l.cfg.MaxInlineKeys)
		}
		if len(keyIDs)+len(inlineLines) > l.cfg.MaxKeysPerUser {
			return invalid("at most %d keys per user allowed", l.cfg.MaxKeysPerUser)
		}
		inline := make([]PublicKey, 0, len(inlineLines))
		seen := map[string]bool{}
		for i, line := range inlineLines {
			pk, err := ParsePublicKey(line, l.cfg.KeyPolicy())
			if err != nil {
				return invalid("inline key %d: %w", i+1, err)
			}
			if !seen[pk.Fingerprint] {
				seen[pk.Fingerprint] = true
				inline = append(inline, pk)
			}
		}
		srvs, err := q.ListSSHTargetServers(ctx, sqlc.ListSSHTargetServersParams{TargetKind: TargetServer, TargetID: serverID})
		if err != nil {
			return err
		}
		if len(srvs) == 0 {
			return fmt.Errorf("server %w", ErrNotFound)
		}
		serverName = srvs[0].Name
		keys, err := q.GetSSHKeysByIDs(ctx, keyIDs)
		if err != nil {
			return err
		}
		if len(keys) != len(keyIDs) {
			return fmt.Errorf("library key %w", ErrNotFound)
		}
		for _, k := range keys {
			if k.ExpiresAt != nil && !k.ExpiresAt.After(l.now()) {
				return fmt.Errorf("%w: key %q is expired", ErrPrecondition, k.Name)
			}
		}
		if _, err := q.DeleteServerSSHKeyAssignmentsOfUser(ctx, sqlc.DeleteServerSSHKeyAssignmentsOfUserParams{TargetID: serverID, UnixUser: user}); err != nil {
			return err
		}
		for _, id := range keyIDs {
			if _, err := q.CreateSSHKeyAssignment(ctx, sqlc.CreateSSHKeyAssignmentParams{
				KeyID: id, TargetKind: TargetServer, TargetID: serverID, UnixUser: user, CreatedBy: a.Username,
			}); err != nil {
				return mapUnique(err)
			}
		}
		if _, err := q.DeleteSSHInlineKeys(ctx, sqlc.DeleteSSHInlineKeysParams{ServerID: serverID, UnixUser: user}); err != nil {
			return err
		}
		fps := make([]string, 0, len(inline))
		for _, pk := range inline {
			fps = append(fps, pk.Fingerprint)
			if err := q.InsertSSHInlineKey(ctx, sqlc.InsertSSHInlineKeyParams{
				ServerID: serverID, UnixUser: user, Fingerprint: pk.Fingerprint, Type: pk.Type,
				PublicKey: pk.Key(), Comment: pk.Comment, CreatedBy: a.Username,
			}); err != nil {
				return err
			}
		}
		e.Details["key_ids"] = idStrings(keyIDs)
		e.Details["inline_fingerprints"] = fps
		desired, err := NewResolver(q, l.now).Effective(ctx, serverID, user)
		if err != nil {
			return err
		}
		if len(desired) > l.cfg.MaxKeysPerUser {
			return invalid("%d effective keys exceed the limit of %d", len(desired), l.cfg.MaxKeysPerUser)
		}
		res.Desired = desired
		e.Details["effective_keys"] = len(desired)
		return nil
	})
	if err != nil {
		return res, err
	}
	if l.syncer == nil {
		res.Error = "no syncer configured"
		return res, nil
	}
	sr := l.syncer.SyncServer(ctx, serverID, serverName, []string{user}, Meta{RequestedBy: a.Username, AuditID: auditID})
	res.Applied = sr.Status == StatusOK
	switch {
	case sr.Status == StatusOffline:
		res.Error = "server is not connected; the keys are applied by the next sync"
	case !res.Applied && len(sr.Users) > 0 && sr.Users[0].Error != "":
		res.Error = sr.Users[0].Error
	case !res.Applied:
		res.Error = sr.Error
	}
	return res, nil
}

// Desired returns the effective keys of user on a server and the last push.
func (l *Library) Desired(ctx context.Context, serverID uuid.UUID, user string) ([]EffectiveKey, *sqlc.SshKeySyncState, error) {
	sk, err := NewResolver(l.q, l.now).Server(ctx, serverID)
	if err != nil {
		return nil, nil, err
	}
	var last *sqlc.SshKeySyncState
	if s, ok := sk.LastSync[user]; ok {
		last = &s
	}
	return sk.Effective[user], last, nil
}

// ForgetServerUser removes the server-level assignments, inline keys and the
// sync state of a unix user on a server (after the user was deleted there).
// Cluster assignments are kept.
func (l *Library) ForgetServerUser(ctx context.Context, serverID uuid.UUID, user string) error {
	return pgx.BeginFunc(ctx, l.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		if _, err := q.DeleteServerSSHKeyAssignmentsOfUser(ctx, sqlc.DeleteServerSSHKeyAssignmentsOfUserParams{TargetID: serverID, UnixUser: user}); err != nil {
			return err
		}
		if _, err := q.DeleteSSHInlineKeys(ctx, sqlc.DeleteSSHInlineKeysParams{ServerID: serverID, UnixUser: user}); err != nil {
			return err
		}
		_, err := q.DeleteSSHKeySyncState(ctx, sqlc.DeleteSSHKeySyncStateParams{ServerID: serverID, UnixUser: user})
		return err
	})
}

// ------------------------------------------------------------------ helpers

func (l *Library) checkTarget(ctx context.Context, q *sqlc.Queries, t Target) error {
	ok, err := q.SSHTargetExists(ctx, sqlc.SSHTargetExistsParams{TargetKind: t.Kind, TargetID: t.ID})
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("target %w", ErrNotFound)
	}
	return nil
}

func (l *Library) enqueueSync(ctx context.Context, db sqlc.DBTX, a Actor, p SyncPayload) (uuid.UUID, error) {
	rec, err := l.jobs.Enqueue(ctx, db, KindSync, p, jobs.EnqueueOptions{
		CreatedBy: a.Username, CreatedByID: a.UserID,
		TargetKind: Target{Kind: p.TargetKind}.auditKind(), TargetID: p.TargetID.String(),
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("enqueue sync: %w", err)
	}
	return rec.ID, nil
}

// enqueueForKeys enqueues one sync job per target the keys are assigned to.
func (l *Library) enqueueForKeys(ctx context.Context, q *sqlc.Queries, db sqlc.DBTX, a Actor, keyIDs []uuid.UUID, reason string) ([]uuid.UUID, error) {
	targets, err := q.ListSSHKeyAssignmentTargets(ctx, keyIDs)
	if err != nil {
		return nil, err
	}
	return l.enqueueTargets(ctx, db, a, targets, reason)
}

func (l *Library) enqueueTargets(ctx context.Context, db sqlc.DBTX, a Actor, rows []sqlc.ListSSHKeyAssignmentTargetsRow, reason string) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	for _, p := range GroupTargets(rows, reason) {
		id, err := l.enqueueSync(ctx, db, a, p)
		if err != nil {
			return ids, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// GroupTargets groups (target, unix user) rows into one sync payload per
// target (sorted by kind and id).
func GroupTargets(rows []sqlc.ListSSHKeyAssignmentTargetsRow, reason string) []SyncPayload {
	idx := map[Target]int{}
	var out []SyncPayload
	for _, r := range rows {
		t := Target{Kind: r.TargetKind, ID: r.TargetID}
		i, ok := idx[t]
		if !ok {
			i = len(out)
			idx[t] = i
			out = append(out, SyncPayload{TargetKind: t.Kind, TargetID: t.ID, Reason: reason})
		}
		if !slices.Contains(out[i].UnixUsers, r.UnixUser) {
			out[i].UnixUsers = append(out[i].UnixUsers, r.UnixUser)
		}
	}
	for i := range out {
		sort.Strings(out[i].UnixUsers)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TargetKind != out[j].TargetKind {
			return out[i].TargetKind < out[j].TargetKind
		}
		return out[i].TargetID.String() < out[j].TargetID.String()
	})
	return out
}

func mapUnique(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "23505":
			switch pe.ConstraintName {
			case "ssh_keys_fingerprint_key":
				return fmt.Errorf("a key with this fingerprint %w in the library", ErrAlreadyExists)
			case "ssh_keys_name_key":
				return fmt.Errorf("a key with this name %w", ErrAlreadyExists)
			}
			return fmt.Errorf("entry %w", ErrAlreadyExists)
		case "23503":
			return fmt.Errorf("referenced object %w", ErrNotFound)
		}
	}
	return err
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func timePtrEqual(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func idStrings(ids []uuid.UUID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}

func dedupe(s []string) []string {
	var out []string
	for _, v := range s {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

func dedupeIDs(s []uuid.UUID) []uuid.UUID {
	var out []uuid.UUID
	for _, v := range s {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// jobEnqueueOptionsSystem are the enqueue options of jobs started by the panel itself.
func jobEnqueueOptionsSystem(p SyncPayload) jobs.EnqueueOptions {
	return jobs.EnqueueOptions{CreatedBy: "system", TargetKind: Target{Kind: p.TargetKind}.auditKind(), TargetID: p.TargetID.String()}
}
