// Package maintenance implements the maintenance mode of servers (Phase 1
// step 5): a time limited window (servers.maintenance_until /
// maintenance_reason) during which alerts of the server are silenced
// (panel/internal/alerts reads the column, Service.MaintenanceUntil implements
// alerts.MaintenanceSource) and staged rollouts skip the server unless the
// rollout explicitly includes servers in maintenance.
//
// Hooks: Phase 2 registers a Hook that drains a Kubernetes node before it
// enters maintenance (Enter fails → the window is not set) and uncordons it
// when the window is cleared or expires (Exit). Expired windows are cleared by
// Service.Run (Exit hooks, audit as actor "system").
//
// Every Set/Clear is audited with its result.
package maintenance

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

const auditWriteTimeout = 5 * time.Second

// Hook is called around maintenance windows (MaintenanceHook of the
// milestone description). Enter runs before the window is stored; an error
// aborts SetMaintenance. Exit runs after the window was cleared or expired;
// errors are logged and audited.
type Hook interface {
	Enter(ctx context.Context, serverID uuid.UUID) error
	Exit(ctx context.Context, serverID uuid.UUID) error
}

// MaintenanceHook is an alias of Hook.
type MaintenanceHook = Hook //nolint:revive // name from the milestone description

// Store is the database access (*sqlc.Queries).
type Store interface {
	SetServerMaintenance(ctx context.Context, arg sqlc.SetServerMaintenanceParams) (sqlc.SetServerMaintenanceRow, error)
	ClearServerMaintenance(ctx context.Context, id uuid.UUID) (sqlc.ClearServerMaintenanceRow, error)
	GetServerMaintenance(ctx context.Context, id uuid.UUID) (sqlc.GetServerMaintenanceRow, error)
	ListServersInMaintenance(ctx context.Context, at time.Time) ([]sqlc.ListServersInMaintenanceRow, error)
	ListExpiredMaintenance(ctx context.Context, at time.Time) ([]sqlc.ListExpiredMaintenanceRow, error)
}

var _ Store = (*sqlc.Queries)(nil)

// conditionalExpirer is an optional Store capability that clears a server's
// maintenance window only when it is still expired at the given timestamp.
type conditionalExpirer interface {
	ExpireServerMaintenance(ctx context.Context, id uuid.UUID, at time.Time) (sqlc.ClearServerMaintenanceRow, error)
}

const expireServerMaintenanceSQL = `UPDATE servers
SET maintenance_until = NULL, maintenance_reason = '', maintenance_set_by = ''
WHERE id = $1 AND maintenance_until IS NOT NULL AND maintenance_until <= $2::timestamptz
RETURNING id, name, maintenance_until, maintenance_reason, maintenance_set_by`

type serverLock struct {
	ch   chan struct{}
	refs int
}

// Auditor writes audit entries (*audit.Logger).
type Auditor interface {
	Write(ctx context.Context, e audit.Entry) error
}

// Duration is a JSON duration string.
type Duration = jobs.Duration

// Config is the "maintenance" section of the panel configuration.
type Config struct {
	// MaxDuration is the longest window that can be set.
	MaxDuration Duration `json:"max_duration"`
	// MaxReasonLength bounds the reason (characters).
	MaxReasonLength int `json:"max_reason_length"`
	// ExpiryInterval is how often expired windows are cleared (Exit hooks).
	ExpiryInterval Duration `json:"expiry_interval"`
	// HookTimeout bounds one Enter/Exit hook call (drain can be slow).
	HookTimeout Duration `json:"hook_timeout"`
}

// DefaultConfig returns the defaults.
func DefaultConfig() Config {
	return Config{
		MaxDuration:     Duration{Duration: 30 * 24 * time.Hour},
		MaxReasonLength: 500,
		ExpiryInterval:  Duration{Duration: time.Minute},
		HookTimeout:     Duration{Duration: 15 * time.Minute},
	}
}

// Validate checks the configuration.
func (c Config) Validate() error {
	var errs []error
	if c.MaxDuration.Duration < time.Minute || c.MaxDuration.Duration > 366*24*time.Hour {
		errs = append(errs, errors.New("maintenance.max_duration must be between 1m and 366d"))
	}
	if c.MaxReasonLength < 10 || c.MaxReasonLength > 4000 {
		errs = append(errs, errors.New("maintenance.max_reason_length must be between 10 and 4000"))
	}
	if c.ExpiryInterval.Duration < time.Second {
		errs = append(errs, errors.New("maintenance.expiry_interval must be at least 1s"))
	}
	if c.HookTimeout.Duration < time.Second {
		errs = append(errs, errors.New("maintenance.hook_timeout must be at least 1s"))
	}
	return errors.Join(errs...)
}

// Window is an active maintenance window.
type Window struct {
	ServerID   uuid.UUID
	ServerName string
	Until      time.Time
	Reason     string
	SetBy      string
}

// Actor is who performs a change (for the audit log).
type Actor struct {
	UserID uuid.UUID
	Name   string
	IP     string
}

// Errors.
var (
	ErrNotFound = errors.New("server not found")
	// ErrInvalid wraps validation errors.
	ErrInvalid = errors.New("invalid maintenance request")
	// ErrHook wraps an Enter hook failure.
	ErrHook = errors.New("maintenance hook failed")
)

// Service sets and clears maintenance windows.
type Service struct {
	store Store
	db    sqlc.DBTX
	audit Auditor
	hooks []Hook
	cfg   Config
	log   *slog.Logger
	now   func() time.Time
	// locks serializes Set, Clear and ExpireOnce per server in-process so an
	// expiry pass cannot wipe an active or concurrently extended window.
	// Entries are refcounted and deleted when idle.
	lockMu sync.Mutex
	locks  map[uuid.UUID]*serverLock
}

// New returns the service.
func New(store Store, al Auditor, cfg Config, log *slog.Logger) (*Service, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if store == nil || al == nil || log == nil {
		return nil, errors.New("maintenance: missing dependency")
	}
	return &Service{
		store: store,
		audit: al,
		cfg:   cfg,
		log:   log.With("component", "maintenance"),
		now:   time.Now,
		locks: map[uuid.UUID]*serverLock{},
	}, nil
}

// SetDB configures the database handle used for conditional cross-instance
// expiry updates when store does not implement conditionalExpirer.
func (s *Service) SetDB(db sqlc.DBTX) {
	s.db = db
}

// AddHook registers a hook (before the service is used).
func (s *Service) AddHook(h Hook) {
	if h == nil {
		return
	}
	s.hooks = append(s.hooks, h)
}

// ValidateReason checks and cleans a reason.
func (s *Service) ValidateReason(reason string) (string, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return "", fmt.Errorf("%w: reason is required", ErrInvalid)
	}
	if utf8.RuneCountInString(reason) > s.cfg.MaxReasonLength {
		return "", fmt.Errorf("%w: reason longer than %d characters", ErrInvalid, s.cfg.MaxReasonLength)
	}
	if !utf8.ValidString(reason) || strings.ContainsFunc(reason, unicode.IsControl) {
		return "", fmt.Errorf("%w: reason contains control characters", ErrInvalid)
	}
	return reason, nil
}

func (s *Service) entry(a Actor, action string, id uuid.UUID) audit.Entry {
	return audit.Entry{
		ActorUserID: uuid.NullUUID{UUID: a.UserID, Valid: a.UserID != uuid.Nil},
		Actor:       textutil.Clean(a.Name, audit.MaxFieldLen),
		IP:          textutil.Clean(a.IP, audit.MaxFieldLen),
		Action:      textutil.Clean(action, audit.MaxFieldLen),
		TargetKind:  "server",
		TargetID:    id.String(),
		Details:     map[string]any{},
		Result:      audit.ResultOK,
	}
}

func (s *Service) write(ctx context.Context, e audit.Entry, err error) {
	if err != nil {
		e.Result, e.Error = audit.ResultError, textutil.Clean(err.Error(), 500)
		if errors.Is(err, ErrInvalid) {
			e.Result = audit.ResultDenied
		}
	}
	e.Actor = textutil.Clean(e.Actor, audit.MaxFieldLen)
	e.IP = textutil.Clean(e.IP, audit.MaxFieldLen)
	e.Action = textutil.Clean(e.Action, audit.MaxFieldLen)
	e.TargetKind = textutil.Clean(e.TargetKind, audit.MaxFieldLen)
	e.TargetID = textutil.Clean(e.TargetID, audit.MaxFieldLen)
	e.Details = textutil.CleanMap(e.Details, audit.MaxDetailValueLen)
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditWriteTimeout)
	defer cancel()
	if aerr := s.audit.Write(actx, e); aerr != nil {
		s.log.Error("audit maintenance change failed", "action", e.Action, "target_id", e.TargetID, "actor", e.Actor, "result", e.Result, "err", aerr)
	}
}

// Set puts a server into maintenance until the given time. Enter hooks run
// first (only when the server was not in maintenance yet); a hook error
// aborts. Extending an active window does not run hooks again.
func (s *Service) Set(ctx context.Context, a Actor, serverID uuid.UUID, until time.Time, reason string) (w Window, err error) {
	a.Name = textutil.Clean(a.Name, audit.MaxFieldLen)
	e := s.entry(a, "server.maintenance.set", serverID)
	e.Details["until"] = until.UTC().Format(time.RFC3339)
	defer func() {
		if r := recover(); r != nil {
			s.write(ctx, e, fmt.Errorf("panic: %s", textutil.Clean(fmt.Sprint(r), 500)))
			panic(r)
		}
		s.write(ctx, e, err)
	}()

	reason, err = s.ValidateReason(reason)
	if err != nil {
		return Window{}, err
	}
	e.Details["reason"] = reason
	now := s.now()
	if !until.After(now) {
		return Window{}, fmt.Errorf("%w: until must lie in the future", ErrInvalid)
	}
	if until.Sub(now) > s.cfg.MaxDuration.Duration {
		return Window{}, fmt.Errorf("%w: maintenance window longer than %s", ErrInvalid, s.cfg.MaxDuration.Duration)
	}
	unlock, err := s.lockServer(ctx, serverID)
	if err != nil {
		return Window{}, err
	}
	defer unlock()
	cur, err := s.store.GetServerMaintenance(ctx, serverID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Window{}, ErrNotFound
	}
	if err != nil {
		return Window{}, err
	}
	e.Details["name"] = cur.Name
	active := cur.MaintenanceUntil != nil && cur.MaintenanceUntil.After(now)
	e.Details["extended"] = active
	entered := false
	if !active {
		for i, h := range s.hooks {
			if cerr := ctx.Err(); cerr != nil {
				s.rollbackEnterHooks(ctx, i-1, serverID, "after canceled context")
				return Window{}, cerr
			}
			if herr := s.callHook(ctx, h.Enter, serverID); herr != nil {
				// Undo the hooks that already entered (e.g. uncordon).
				s.rollbackEnterHooks(ctx, i-1, serverID, "after failed enter")
				return Window{}, fmt.Errorf("%w: %w", ErrHook, herr)
			}
		}
		entered = true
	}
	u := until.UTC()
	row, err := s.store.SetServerMaintenance(ctx, sqlc.SetServerMaintenanceParams{
		ID: serverID, MaintenanceUntil: &u, MaintenanceReason: reason, MaintenanceSetBy: a.Name,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		if entered {
			s.rollbackEnterHooks(ctx, len(s.hooks)-1, serverID, "after missing server on set")
		}
		return Window{}, ErrNotFound
	}
	if err != nil {
		if entered {
			s.rollbackEnterHooks(ctx, len(s.hooks)-1, serverID, "after failed db write")
		}
		return Window{}, err
	}
	return Window{ServerID: row.ID, ServerName: row.Name, Until: deref(row.MaintenanceUntil), Reason: row.MaintenanceReason,
		SetBy: row.MaintenanceSetBy}, nil
}

func (s *Service) rollbackEnterHooks(ctx context.Context, lastIdx int, serverID uuid.UUID, reason string) {
	rctx := context.WithoutCancel(ctx)
	for j := lastIdx; j >= 0; j-- {
		if xerr := s.callHook(rctx, s.hooks[j].Exit, serverID); xerr != nil {
			s.log.Error("maintenance exit hook "+reason, "server_id", serverID, "hook_index", j, "err", xerr)
		}
	}
}

func (s *Service) acquireLockEntry(id uuid.UUID) *serverLock {
	s.lockMu.Lock()
	defer s.lockMu.Unlock()
	if s.locks == nil {
		s.locks = map[uuid.UUID]*serverLock{}
	}
	l, ok := s.locks[id]
	if !ok {
		l = &serverLock{ch: make(chan struct{}, 1)}
		s.locks[id] = l
	}
	l.refs++
	return l
}

func (s *Service) releaseLockEntry(id uuid.UUID, l *serverLock) {
	s.lockMu.Lock()
	l.refs--
	if l.refs == 0 {
		delete(s.locks, id)
	}
	s.lockMu.Unlock()
}

func (s *Service) lockServer(ctx context.Context, id uuid.UUID) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l := s.acquireLockEntry(id)
	select {
	case l.ch <- struct{}{}:
		return func() {
			<-l.ch
			s.releaseLockEntry(id, l)
		}, nil
	case <-ctx.Done():
		s.releaseLockEntry(id, l)
		return nil, ctx.Err()
	}
}

func (s *Service) tryLockServer(id uuid.UUID) (func(), bool) {
	l := s.acquireLockEntry(id)
	select {
	case l.ch <- struct{}{}:
		return func() {
			<-l.ch
			s.releaseLockEntry(id, l)
		}, true
	default:
		s.releaseLockEntry(id, l)
		return nil, false
	}
}

// Clear ends the maintenance window of a server and runs the Exit hooks
// (in reverse order) if a window was active.
func (s *Service) Clear(ctx context.Context, a Actor, serverID uuid.UUID) (err error) {
	e := s.entry(a, "server.maintenance.clear", serverID)
	defer func() {
		if r := recover(); r != nil {
			s.write(ctx, e, fmt.Errorf("panic: %s", textutil.Clean(fmt.Sprint(r), 500)))
			panic(r)
		}
		s.write(ctx, e, err)
	}()
	unlock, err := s.lockServer(ctx, serverID)
	if err != nil {
		return err
	}
	defer unlock()
	cur, err := s.store.GetServerMaintenance(ctx, serverID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	e.Details["name"] = cur.Name
	return s.clear(ctx, serverID, cur.MaintenanceUntil != nil, e.Details)
}

func (s *Service) clear(ctx context.Context, serverID uuid.UUID, hadWindow bool, details map[string]any) error {
	if _, err := s.store.ClearServerMaintenance(ctx, serverID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if !hadWindow {
		details["was_active"] = false
		return nil
	}
	return s.runExitHooks(ctx, serverID)
}

func (s *Service) expireClear(ctx context.Context, serverID uuid.UUID, at time.Time) (bool, error) {
	var err error
	if ce, ok := s.store.(conditionalExpirer); ok {
		_, err = ce.ExpireServerMaintenance(ctx, serverID, at)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
	} else if s.db != nil {
		var row sqlc.ClearServerMaintenanceRow
		err = s.db.QueryRow(ctx, expireServerMaintenanceSQL, serverID, at).Scan(
			&row.ID, &row.Name, &row.MaintenanceUntil, &row.MaintenanceReason, &row.MaintenanceSetBy,
		)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
	} else {
		_, err = s.store.ClearServerMaintenance(ctx, serverID)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, ErrNotFound
		}
	}
	if err != nil {
		return false, err
	}
	return true, s.runExitHooks(ctx, serverID)
}

func (s *Service) runExitHooks(ctx context.Context, serverID uuid.UUID) error {
	var hookErrs []error
	for i := len(s.hooks) - 1; i >= 0; i-- {
		if cerr := ctx.Err(); cerr != nil {
			s.log.Warn("maintenance exit hook skipped: context canceled", "server_id", serverID, "hook_index", i, "err", cerr)
			alreadyReported := false
			for _, herr := range hookErrs {
				if errors.Is(herr, cerr) {
					alreadyReported = true
					break
				}
			}
			if !alreadyReported {
				hookErrs = append(hookErrs, cerr)
			}
			break
		}
		if err := s.callHook(ctx, s.hooks[i].Exit, serverID); err != nil {
			hookErrs = append(hookErrs, err)
		}
	}
	if len(hookErrs) > 0 {
		return fmt.Errorf("%w: %w", ErrHook, errors.Join(hookErrs...))
	}
	return nil
}

func (s *Service) callHook(ctx context.Context, f func(context.Context, uuid.UUID) error, id uuid.UUID) (err error) {
	if f == nil {
		return nil
	}
	hctx, cancel := context.WithTimeout(ctx, s.cfg.HookTimeout.Duration)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			msg := textutil.Clean(fmt.Sprint(r), 500)
			s.log.Error("maintenance hook panicked", "server_id", id, "panic", msg)
			err = fmt.Errorf("hook panic: %s", msg)
		}
	}()
	return f(hctx, id)
}

// List returns the active windows.
func (s *Service) List(ctx context.Context) ([]Window, error) {
	rows, err := s.store.ListServersInMaintenance(ctx, s.now())
	if err != nil {
		return nil, err
	}
	out := make([]Window, 0, len(rows))
	for _, r := range rows {
		out = append(out, Window{ServerID: r.ID, ServerName: r.Name, Until: deref(r.MaintenanceUntil),
			Reason: r.MaintenanceReason, SetBy: r.MaintenanceSetBy})
	}
	return out, nil
}

// MaintenanceUntil implements alerts.MaintenanceSource.
func (s *Service) MaintenanceUntil(ctx context.Context) (map[uuid.UUID]time.Time, error) {
	ws, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]time.Time, len(ws))
	for _, w := range ws {
		out[w.ServerID] = w.Until
	}
	return out, nil
}

// ExpireOnce clears expired windows (Exit hooks run, audited as "system").
func (s *Service) ExpireOnce(ctx context.Context) (int, error) {
	rows, err := s.store.ListExpiredMaintenance(ctx, s.now())
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range rows {
		if ctx.Err() != nil {
			return n, ctx.Err()
		}
		if s.expireServer(ctx, r.ID) {
			n++
		}
	}
	return n, nil
}

func (s *Service) expireServer(ctx context.Context, id uuid.UUID) (expired bool) {
	unlock, ok := s.tryLockServer(id)
	if !ok {
		return false // Set or Clear is currently running for this server; retry next tick.
	}
	defer unlock()
	cur, err := s.store.GetServerMaintenance(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false
	}
	if err != nil {
		s.log.Warn("re-check expired maintenance window", "server_id", id, "err", err)
		return false
	}
	now := s.now()
	if cur.MaintenanceUntil == nil || cur.MaintenanceUntil.After(now) {
		return false // cleared or extended since ListExpiredMaintenance
	}
	e := s.entry(Actor{Name: "system"}, "server.maintenance.expire", id)
	e.Details["name"] = cur.Name
	e.Details["until"] = deref(cur.MaintenanceUntil).UTC().Format(time.RFC3339)
	var (
		cerr    error
		skipped bool
	)
	defer func() {
		if r := recover(); r != nil {
			s.write(ctx, e, fmt.Errorf("panic: %s", textutil.Clean(fmt.Sprint(r), 500)))
			panic(r)
		}
		if skipped {
			return
		}
		s.write(ctx, e, cerr)
	}()
	var cleared bool
	cleared, cerr = s.expireClear(ctx, id, now)
	if !cleared && cerr == nil {
		skipped = true
		return false // cleared or extended concurrently on another instance
	}
	return cerr == nil || errors.Is(cerr, ErrHook)
}

// Run clears expired windows every ExpiryInterval until ctx ends.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(s.cfg.ExpiryInterval.Duration)
	defer t.Stop()
	for {
		if _, err := s.ExpireOnce(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("expire maintenance windows", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func deref(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}
