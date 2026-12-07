package accounts

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
)

// Target kinds (ssh_key_assignments.target_kind).
const (
	TargetServer  = "server"
	TargetCluster = "cluster"
)

// Source of an effective key.
type Source string

// Sources.
const (
	SourceServer  Source = "server"
	SourceCluster Source = "cluster"
	SourceInline  Source = "inline"
)

// Key is a library key (or an inline key with ID = uuid.Nil).
type Key struct {
	ID          uuid.UUID
	Name        string
	Type        string
	PublicKey   string // "type base64"
	Fingerprint string
	Comment     string
	ExpiresAt   *time.Time
}

// Expired reports whether the key is expired at now.
func (k Key) Expired(now time.Time) bool { return k.ExpiresAt != nil && !k.ExpiresAt.After(now) }

// Line returns the authorized_keys line.
func (k Key) Line() string { return KeyLine(k.PublicKey, k.Comment) }

// Assignment is an assignment of a key to a unix user on a target.
type Assignment struct {
	TargetKind string
	TargetID   uuid.UUID
	UnixUser   string
	Key        Key
}

// InlineKey is a key stored for one server and unix user.
type InlineKey struct {
	UnixUser string
	Key      Key
}

// EffectiveKey is a key that belongs into the managed block of a user.
type EffectiveKey struct {
	Key
	Sources    []Source
	ClusterIDs []uuid.UUID
}

// Resolve computes the effective keys per unix user of a server:
// assignments to the server ∪ assignments to the clusters in clusterIDs (the
// clusters the server is a member of) ∪ inline keys. Assignments to other
// targets are ignored, expired keys excluded, keys deduplicated by
// fingerprint (sources merged). Keys are sorted by fingerprint; users that
// end up without keys are absent.
func Resolve(serverID uuid.UUID, clusterIDs []uuid.UUID, assignments []Assignment, inline []InlineKey, now time.Time) map[string][]EffectiveKey {
	type acc struct {
		key     EffectiveKey
		sources map[Source]bool
	}
	perUser := map[string]map[string]*acc{}
	add := func(user string, k Key, src Source, clusterID uuid.UUID) {
		if k.Expired(now) {
			return
		}
		m := perUser[user]
		if m == nil {
			m = map[string]*acc{}
			perUser[user] = m
		}
		a := m[k.Fingerprint]
		if a == nil {
			a = &acc{key: EffectiveKey{Key: k}, sources: map[Source]bool{}}
			m[k.Fingerprint] = a
		} else if a.key.ID == uuid.Nil && k.ID != uuid.Nil {
			// Prefer the library entry (name, comment) over an inline copy.
			a.key.Key = k
		}
		a.sources[src] = true
		if src == SourceCluster && !slices.Contains(a.key.ClusterIDs, clusterID) {
			a.key.ClusterIDs = append(a.key.ClusterIDs, clusterID)
		}
	}
	for _, as := range assignments {
		switch {
		case as.TargetKind == TargetServer && as.TargetID == serverID:
			add(as.UnixUser, as.Key, SourceServer, uuid.Nil)
		case as.TargetKind == TargetCluster && slices.Contains(clusterIDs, as.TargetID):
			add(as.UnixUser, as.Key, SourceCluster, as.TargetID)
		}
	}
	for _, in := range inline {
		add(in.UnixUser, in.Key, SourceInline, uuid.Nil)
	}
	out := make(map[string][]EffectiveKey, len(perUser))
	for user, m := range perUser {
		keys := make([]EffectiveKey, 0, len(m))
		for _, a := range m {
			for _, s := range []Source{SourceServer, SourceCluster, SourceInline} {
				if a.sources[s] {
					a.key.Sources = append(a.key.Sources, s)
				}
			}
			sort.Slice(a.key.ClusterIDs, func(i, j int) bool { return a.key.ClusterIDs[i].String() < a.key.ClusterIDs[j].String() })
			keys = append(keys, a.key)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i].Fingerprint < keys[j].Fingerprint })
		out[user] = keys
	}
	return out
}

// Lines returns the authorized_keys lines of keys (in order).
func Lines(keys []EffectiveKey) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = k.Line()
	}
	return out
}

// Fingerprints returns the sorted fingerprints of keys.
func Fingerprints(keys []EffectiveKey) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = k.Fingerprint
	}
	sort.Strings(out)
	return out
}

// ResolverStore is the database access of the Resolver (*sqlc.Queries).
type ResolverStore interface {
	ListSSHKeyRowsForServer(ctx context.Context, serverID uuid.UUID) ([]sqlc.ListSSHKeyRowsForServerRow, error)
	ListSSHClusterIDsOfServer(ctx context.Context, serverID uuid.UUID) ([]uuid.UUID, error)
	ListSSHInlineKeys(ctx context.Context, arg sqlc.ListSSHInlineKeysParams) ([]sqlc.SshInlineKey, error)
	ListSSHKeySyncState(ctx context.Context, serverID uuid.UUID) ([]sqlc.SshKeySyncState, error)
}

var _ ResolverStore = (*sqlc.Queries)(nil)

// ServerKeys is the resolved key state of a server.
type ServerKeys struct {
	// Effective keys per unix user (expired keys excluded).
	Effective map[string][]EffectiveKey
	// Users that have assignments (also expired ones), inline keys or a
	// previous push: the users a full sync of the server covers.
	Users []string
	// LastSync per unix user (previous push).
	LastSync map[string]sqlc.SshKeySyncState
}

// Resolver resolves effective keys from the database.
type Resolver struct {
	store ResolverStore
	now   func() time.Time
}

// NewResolver returns a resolver.
func NewResolver(store ResolverStore, now func() time.Time) *Resolver {
	if now == nil {
		now = time.Now
	}
	return &Resolver{store: store, now: now}
}

// Server resolves the key state of a server.
func (r *Resolver) Server(ctx context.Context, serverID uuid.UUID) (ServerKeys, error) {
	if r == nil || r.store == nil {
		return ServerKeys{}, errors.New("accounts: resolver not configured")
	}
	rows, err := r.store.ListSSHKeyRowsForServer(ctx, serverID)
	if err != nil {
		return ServerKeys{}, fmt.Errorf("load assignments: %w", err)
	}
	clusters, err := r.store.ListSSHClusterIDsOfServer(ctx, serverID)
	if err != nil {
		return ServerKeys{}, fmt.Errorf("load cluster memberships: %w", err)
	}
	inl, err := r.store.ListSSHInlineKeys(ctx, sqlc.ListSSHInlineKeysParams{ServerID: serverID})
	if err != nil {
		return ServerKeys{}, fmt.Errorf("load inline keys: %w", err)
	}
	states, err := r.store.ListSSHKeySyncState(ctx, serverID)
	if err != nil {
		return ServerKeys{}, fmt.Errorf("load sync state: %w", err)
	}
	users := map[string]bool{}
	as := make([]Assignment, 0, len(rows))
	for _, row := range rows {
		users[row.UnixUser] = true
		as = append(as, Assignment{TargetKind: row.TargetKind, TargetID: row.TargetID, UnixUser: row.UnixUser, Key: Key{
			ID: row.KeyID, Name: row.KeyName, Type: row.Type, PublicKey: row.PublicKey, Fingerprint: row.Fingerprint,
			Comment: row.Comment, ExpiresAt: row.ExpiresAt,
		}})
	}
	inline := make([]InlineKey, 0, len(inl))
	for _, k := range inl {
		users[k.UnixUser] = true
		inline = append(inline, InlineKey{UnixUser: k.UnixUser, Key: Key{
			Type: k.Type, PublicKey: k.PublicKey, Fingerprint: k.Fingerprint, Comment: k.Comment,
		}})
	}
	last := make(map[string]sqlc.SshKeySyncState, len(states))
	for _, s := range states {
		users[s.UnixUser] = true
		last[s.UnixUser] = s
	}
	sk := ServerKeys{Effective: Resolve(serverID, clusters, as, inline, r.now()), LastSync: last}
	for u := range users {
		sk.Users = append(sk.Users, u)
	}
	sort.Strings(sk.Users)
	return sk, nil
}

// Effective returns the effective keys of one unix user on a server.
func (r *Resolver) Effective(ctx context.Context, serverID uuid.UUID, user string) ([]EffectiveKey, error) {
	sk, err := r.Server(ctx, serverID)
	if err != nil {
		return nil, err
	}
	return sk.Effective[user], nil
}

func textOrNull(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }
