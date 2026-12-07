package accounts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

// KindSync is the job kind that pushes the effective keys to the servers of
// a target.
const KindSync = "accounts.ssh_keys.sync"

// SyncPayload is the payload of KindSync.
type SyncPayload struct {
	TargetKind string    `json:"target_kind"`
	TargetID   uuid.UUID `json:"target_id"`
	// UnixUsers restricts the sync (empty: every user with assignments,
	// inline keys or a previous push on each server).
	UnixUsers []string `json:"unix_users,omitempty"`
	// Reason is informative ("assign", "unassign", "key.update", "expiry", "manual").
	Reason string `json:"reason,omitempty"`
}

// Validate checks the payload.
func (p SyncPayload) Validate() error {
	if p.TargetKind != TargetServer && p.TargetKind != TargetCluster {
		return errors.New("invalid target kind")
	}
	if p.TargetID == uuid.Nil {
		return errors.New("missing target id")
	}
	if len(p.UnixUsers) > 1000 {
		return errors.New("too many unix users")
	}
	for _, u := range p.UnixUsers {
		if err := ValidateUnixName(u); err != nil {
			return err
		}
	}
	return nil
}

// Sync status values of servers and users.
const (
	StatusOK      = "ok"
	StatusOffline = "offline"
	StatusError   = "error"
	StatusPartial = "partial"
	StatusSkipped = "skipped"
)

// UserSyncResult is the outcome for one unix user on one server.
type UserSyncResult struct {
	UnixUser string `json:"unix_user"`
	Keys     int    `json:"keys"`
	Status   string `json:"status"`
	Error    string `json:"error,omitempty"`
}

// ServerSyncResult is the outcome for one server.
type ServerSyncResult struct {
	ServerID   uuid.UUID        `json:"server_id"`
	ServerName string           `json:"server_name"`
	Status     string           `json:"status"`
	Error      string           `json:"error,omitempty"`
	Users      []UserSyncResult `json:"users,omitempty"`
}

// SyncResult is the result of a sync job.
type SyncResult struct {
	Servers []ServerSyncResult `json:"servers"`
	OK      int                `json:"ok"`
	Offline int                `json:"offline"`
	Failed  int                `json:"failed"`
}

// SyncStore is the database access of the Syncer (*sqlc.Queries).
type SyncStore interface {
	ResolverStore
	ListSSHTargetServers(ctx context.Context, arg sqlc.ListSSHTargetServersParams) ([]sqlc.ListSSHTargetServersRow, error)
	UpsertSSHKeySyncState(ctx context.Context, arg sqlc.UpsertSSHKeySyncStateParams) error
	DeleteSSHKeySyncState(ctx context.Context, arg sqlc.DeleteSSHKeySyncStateParams) (int64, error)
}

var _ SyncStore = (*sqlc.Queries)(nil)

// Output receives progress lines (*jobs.Job).
type Output interface {
	Progress(msg string, percent int)
	Log(msg string)
}

// JobRegistrar registers job handlers (*jobs.Engine).
type JobRegistrar interface {
	Register(kind string, h jobs.HandlerFunc, o jobs.KindOptions) error
}

// Syncer pushes effective keys to servers.
type Syncer struct {
	store    SyncStore
	resolver *Resolver
	agent    *Agent
	cfg      Config
	log      *slog.Logger

	// servers holds one lock (chan struct{}, capacity 1) per server: the
	// keys of a server are resolved and pushed by one sync at a time, so an
	// older snapshot can never be pushed after a newer one. The panel runs
	// as a single instance (docs/ARCHITECTURE.md, Skalierung).
	servers sync.Map
}

// NewSyncer creates the syncer.
func NewSyncer(store SyncStore, agent *Agent, cfg Config, log *slog.Logger, now func() time.Time) (*Syncer, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if store == nil || agent == nil {
		return nil, errors.New("accounts: missing dependency")
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Syncer{store: store, resolver: NewResolver(store, now), agent: agent, cfg: cfg, log: log.With("component", "accounts.sync")}, nil
}

// Resolver returns the resolver used by the syncer.
func (s *Syncer) Resolver() *Resolver { return s.resolver }

// Register registers the KindSync job handler. Pushing the managed block is
// idempotent, so an interrupted job is requeued.
func (s *Syncer) Register(e JobRegistrar) error {
	return e.Register(KindSync, func(ctx context.Context, j *jobs.Job) (any, error) {
		var p SyncPayload
		if err := j.Decode(&p); err != nil {
			return nil, err
		}
		return s.Sync(ctx, p, Meta{RequestedBy: j.CreatedBy, AuditID: "job:" + j.ID.String()}, j)
	}, jobs.KindOptions{MaxAttempts: 3, Timeout: s.cfg.SyncTimeout.Duration, OnLeaseExpiry: jobs.LeaseRequeue})
}

// Sync pushes the effective keys to every server of the payload's target.
// Offline servers are skipped and reported; failures of single servers do
// not fail the job.
func (s *Syncer) Sync(ctx context.Context, p SyncPayload, m Meta, out Output) (SyncResult, error) {
	res := SyncResult{Servers: []ServerSyncResult{}}
	if err := p.Validate(); err != nil {
		return res, err
	}
	servers, err := s.store.ListSSHTargetServers(ctx, sqlc.ListSSHTargetServersParams{TargetKind: p.TargetKind, TargetID: p.TargetID})
	if err != nil {
		return res, jobs.Retryable(fmt.Errorf("load target servers: %w", err))
	}
	if len(servers) == 0 {
		out.Progress("no servers in target", 100)
		return res, nil
	}
	out.Progress(fmt.Sprintf("syncing SSH keys to %d servers", len(servers)), 0)
	results := make([]ServerSyncResult, len(servers))
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		done int
		sem  = make(chan struct{}, s.cfg.SyncConcurrency)
	)
	for i, srv := range servers {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-sem }()
			r := s.SyncServer(ctx, srv.ID, srv.Name, p.UnixUsers, m)
			results[i] = r
			mu.Lock()
			done++
			n := done
			mu.Unlock()
			if r.Status != StatusOK {
				msg := r.Status
				if r.Error != "" {
					msg += ": " + r.Error
				}
				out.Log(fmt.Sprintf("%s: %s", srv.Name, msg))
			}
			out.Progress(fmt.Sprintf("%d/%d servers", n, len(servers)), n*100/len(servers))
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return res, err
	}
	for _, r := range results {
		switch r.Status {
		case StatusOK:
			res.OK++
		case StatusOffline:
			res.Offline++
		default:
			res.Failed++
		}
		res.Servers = append(res.Servers, r)
	}
	out.Progress(fmt.Sprintf("%d synced, %d offline (skipped), %d failed", res.OK, res.Offline, res.Failed), 100)
	return res, nil
}

// SyncServer pushes the effective keys of users (empty: all managed users of
// the server) to one server and records what was pushed.
func (s *Syncer) SyncServer(ctx context.Context, serverID uuid.UUID, name string, users []string, m Meta) ServerSyncResult {
	r := ServerSyncResult{ServerID: serverID, ServerName: name}
	if !s.agent.IsConnected(serverID) {
		r.Status = StatusOffline
		return r
	}
	if err := s.agent.CheckUsable(serverID); err != nil {
		r.Status, r.Error = StatusError, err.Error()
		if errors.Is(err, ErrNotConnected) {
			r.Status, r.Error = StatusOffline, ""
		}
		return r
	}
	unlock, err := s.lockServer(ctx, serverID)
	if err != nil {
		r.Status, r.Error = StatusError, "canceled"
		return r
	}
	defer unlock()
	// Resolved inside the lock: a sync that waited sees the changes made
	// while the previous one was pushing.
	sk, err := s.resolver.Server(ctx, serverID)
	if err != nil {
		s.log.Error("resolve keys", "server_id", serverID, "err", err)
		r.Status, r.Error = StatusError, "cannot resolve keys"
		return r
	}
	if len(users) == 0 {
		users = sk.Users
	}
	ok, failed := 0, 0
	for _, user := range users {
		if ctx.Err() != nil {
			break
		}
		ur := s.syncUser(ctx, serverID, user, sk, m)
		switch ur.Status {
		case StatusOK, StatusSkipped:
			ok++
		default:
			failed++
		}
		r.Users = append(r.Users, ur)
	}
	switch {
	case ctx.Err() != nil:
		r.Status, r.Error = StatusError, "canceled"
	case failed == 0:
		r.Status = StatusOK
	case ok == 0:
		r.Status = StatusError
		r.Error = r.Users[0].Error
	default:
		r.Status = StatusPartial
	}
	return r
}

// lockServer waits until no other sync of the server runs (or ctx ends).
func (s *Syncer) lockServer(ctx context.Context, serverID uuid.UUID) (func(), error) {
	v, _ := s.servers.LoadOrStore(serverID, make(chan struct{}, 1))
	ch := v.(chan struct{})
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Syncer) syncUser(ctx context.Context, serverID uuid.UUID, user string, sk ServerKeys, m Meta) UserSyncResult {
	keys := sk.Effective[user]
	ur := UserSyncResult{UnixUser: user, Keys: len(keys)}
	if err := ValidateUnixName(user); err != nil {
		ur.Status, ur.Error = StatusError, err.Error()
		return ur
	}
	if len(keys) > s.cfg.MaxKeysPerUser {
		ur.Status, ur.Error = StatusError, fmt.Sprintf("%d keys exceed the limit of %d", len(keys), s.cfg.MaxKeysPerUser)
		return ur
	}
	_, pushedBefore := sk.LastSync[user]
	if len(keys) == 0 && !pushedBefore {
		ur.Status = StatusSkipped // never managed, nothing to remove
		return ur
	}
	// Unchanged users are pushed as well: this repairs local changes of the
	// managed block on the server.
	fps := Fingerprints(keys)
	if _, err := Run(ctx, s.agent, serverID, m, s.cfg.ActionTimeout.Duration, s.agent.Protocol().SetManagedKeys(user, Lines(keys))); err != nil {
		ur.Status, ur.Error = StatusError, cleanMsg(err.Error(), 500)
		return ur
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	var err error
	if len(keys) == 0 {
		_, err = s.store.DeleteSSHKeySyncState(sctx, sqlc.DeleteSSHKeySyncStateParams{ServerID: serverID, UnixUser: user})
	} else {
		err = s.store.UpsertSSHKeySyncState(sctx, sqlc.UpsertSSHKeySyncStateParams{ServerID: serverID, UnixUser: user, Fingerprints: fps})
	}
	if err != nil {
		// The push happened; only the bookkeeping failed.
		s.log.Warn("store sync state", "server_id", serverID, "unix_user", user, "err", err)
	}
	ur.Status = StatusOK
	return ur
}
