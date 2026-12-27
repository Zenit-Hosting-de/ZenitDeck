package maintenance

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

type srv struct {
	name   string
	until  *time.Time
	reason string
	by     string
}

type fakeStore struct {
	mu      sync.Mutex
	servers map[uuid.UUID]*srv
	setErr  error
	onList  func()
}

func (f *fakeStore) get(id uuid.UUID) (*srv, error) {
	s, ok := f.servers[id]
	if !ok {
		return nil, pgx.ErrNoRows
	}
	return s, nil
}

func (f *fakeStore) SetServerMaintenance(_ context.Context, p sqlc.SetServerMaintenanceParams) (sqlc.SetServerMaintenanceRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.setErr != nil {
		return sqlc.SetServerMaintenanceRow{}, f.setErr
	}
	s, err := f.get(p.ID)
	if err != nil {
		return sqlc.SetServerMaintenanceRow{}, err
	}
	s.until, s.reason, s.by = p.MaintenanceUntil, p.MaintenanceReason, p.MaintenanceSetBy
	return sqlc.SetServerMaintenanceRow{ID: p.ID, Name: s.name, MaintenanceUntil: s.until, MaintenanceReason: s.reason, MaintenanceSetBy: s.by}, nil
}

func (f *fakeStore) ClearServerMaintenance(_ context.Context, id uuid.UUID) (sqlc.ClearServerMaintenanceRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.get(id)
	if err != nil {
		return sqlc.ClearServerMaintenanceRow{}, err
	}
	s.until, s.reason, s.by = nil, "", ""
	return sqlc.ClearServerMaintenanceRow{ID: id, Name: s.name}, nil
}

func (f *fakeStore) GetServerMaintenance(_ context.Context, id uuid.UUID) (sqlc.GetServerMaintenanceRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, err := f.get(id)
	if err != nil {
		return sqlc.GetServerMaintenanceRow{}, err
	}
	return sqlc.GetServerMaintenanceRow{ID: id, Name: s.name, MaintenanceUntil: s.until, MaintenanceReason: s.reason}, nil
}

func (f *fakeStore) ListServersInMaintenance(_ context.Context, at time.Time) ([]sqlc.ListServersInMaintenanceRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sqlc.ListServersInMaintenanceRow
	for id, s := range f.servers {
		if s.until != nil && s.until.After(at) {
			out = append(out, sqlc.ListServersInMaintenanceRow{ID: id, Name: s.name, MaintenanceUntil: s.until, MaintenanceReason: s.reason})
		}
	}
	return out, nil
}

func (f *fakeStore) ListExpiredMaintenance(_ context.Context, at time.Time) ([]sqlc.ListExpiredMaintenanceRow, error) {
	f.mu.Lock()
	var out []sqlc.ListExpiredMaintenanceRow
	for id, s := range f.servers {
		if s.until != nil && !s.until.After(at) {
			out = append(out, sqlc.ListExpiredMaintenanceRow{ID: id, Name: s.name, MaintenanceUntil: s.until})
		}
	}
	cb := f.onList
	f.mu.Unlock()
	if cb != nil {
		cb()
	}
	return out, nil
}

type fakeAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
	err     error
	onWrite func(context.Context, audit.Entry)
}

func (f *fakeAudit) Write(ctx context.Context, e audit.Entry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.onWrite != nil {
		f.onWrite(ctx, e)
	}
	f.entries = append(f.entries, e)
	return f.err
}

func (f *fakeAudit) last() audit.Entry {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.entries[len(f.entries)-1]
}

type recHook struct {
	calls    []string
	failNext bool
}

func (h *recHook) Enter(_ context.Context, id uuid.UUID) error {
	h.calls = append(h.calls, "enter")
	if h.failNext {
		h.failNext = false
		return errors.New("drain failed")
	}
	return nil
}

func (h *recHook) Exit(_ context.Context, id uuid.UUID) error {
	h.calls = append(h.calls, "exit")
	return nil
}

var now = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

func newService(t *testing.T) (*Service, *fakeStore, *fakeAudit, *recHook, uuid.UUID) {
	t.Helper()
	id := uuid.New()
	st := &fakeStore{servers: map[uuid.UUID]*srv{id: {name: "web1"}}}
	al := &fakeAudit{}
	s, err := New(st, al, DefaultConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }
	h := &recHook{}
	s.AddHook(h)
	return s, st, al, h, id
}

func TestSetValidation(t *testing.T) {
	tests := []struct {
		name   string
		until  time.Time
		reason string
		server bool
		err    error
		result string
	}{
		{"ok", now.Add(time.Hour), "kernel update", true, nil, audit.ResultOK},
		{"past", now.Add(-time.Minute), "x", true, ErrInvalid, audit.ResultDenied},
		{"too long", now.Add(31 * 24 * time.Hour), "x", true, ErrInvalid, audit.ResultDenied},
		{"no reason", now.Add(time.Hour), "  ", true, ErrInvalid, audit.ResultDenied},
		{"control chars", now.Add(time.Hour), "a\x1b[31m", true, ErrInvalid, audit.ResultDenied},
		{"long reason", now.Add(time.Hour), strings.Repeat("x", 501), true, ErrInvalid, audit.ResultDenied},
		{"unknown server", now.Add(time.Hour), "x", false, ErrNotFound, audit.ResultError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _, al, _, id := newService(t)
			if !tt.server {
				id = uuid.New()
			}
			_, err := s.Set(context.Background(), Actor{Name: "alice"}, id, tt.until, tt.reason)
			if !errors.Is(err, tt.err) {
				t.Fatalf("err = %v, want %v", err, tt.err)
			}
			if e := al.last(); e.Result != tt.result || e.Action != "server.maintenance.set" || e.Actor != "alice" {
				t.Fatalf("audit = %+v", e)
			}
		})
	}
}

func TestSetClearHooks(t *testing.T) {
	ctx := context.Background()
	s, st, al, h, id := newService(t)
	w, err := s.Set(ctx, Actor{Name: "alice"}, id, now.Add(time.Hour), "patching")
	if err != nil {
		t.Fatal(err)
	}
	if w.ServerName != "web1" || !w.Until.Equal(now.Add(time.Hour)) || w.SetBy != "alice" {
		t.Fatalf("window = %+v", w)
	}
	// Extending does not enter again.
	if _, err := s.Set(ctx, Actor{Name: "alice"}, id, now.Add(2*time.Hour), "patching longer"); err != nil {
		t.Fatal(err)
	}
	m, err := s.MaintenanceUntil(ctx)
	if err != nil || !m[id].Equal(now.Add(2*time.Hour)) {
		t.Fatalf("MaintenanceUntil = %v, %v", m, err)
	}
	if err := s.Clear(ctx, Actor{Name: "bob"}, id); err != nil {
		t.Fatal(err)
	}
	if st.servers[id].until != nil {
		t.Fatal("not cleared")
	}
	if got := strings.Join(h.calls, ","); got != "enter,exit" {
		t.Fatalf("hook calls = %s", got)
	}
	// Clearing again: no hooks, still audited ok.
	if err := s.Clear(ctx, Actor{Name: "bob"}, id); err != nil || len(h.calls) != 2 {
		t.Fatalf("second clear: %v, %v", err, h.calls)
	}
	if e := al.last(); e.Action != "server.maintenance.clear" || e.Result != audit.ResultOK {
		t.Fatalf("audit = %+v", e)
	}

	// Enter hook failure: window not set.
	h.failNext = true
	if _, err := s.Set(ctx, Actor{Name: "alice"}, id, now.Add(time.Hour), "x"); !errors.Is(err, ErrHook) {
		t.Fatalf("err = %v", err)
	}
	if st.servers[id].until != nil {
		t.Fatal("window set although the hook failed")
	}
	if e := al.last(); e.Result != audit.ResultError {
		t.Fatalf("audit = %+v", e)
	}
}

func TestExpire(t *testing.T) {
	ctx := context.Background()
	s, st, al, h, id := newService(t)
	past := now.Add(-time.Minute)
	st.servers[id].until = &past
	n, err := s.ExpireOnce(ctx)
	if err != nil || n != 1 {
		t.Fatalf("expired %d, %v", n, err)
	}
	if st.servers[id].until != nil || strings.Join(h.calls, ",") != "exit" {
		t.Fatalf("state = %+v, hooks = %v", st.servers[id], h.calls)
	}
	if e := al.last(); e.Action != "server.maintenance.expire" || e.Actor != "system" {
		t.Fatalf("audit = %+v", e)
	}
}

func TestSetRollbackHooksOnDBError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		dbErr  error
		wantIs error
	}{
		{"db error", errors.New("db down"), nil},
		{"row deleted", pgx.ErrNoRows, ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, al, h1, id := newService(t)
			h2 := &recHook{}
			s.AddHook(h2)
			st.setErr = tc.dbErr
			_, err := s.Set(context.Background(), Actor{Name: "alice"}, id, now.Add(time.Hour), "patching")
			if err == nil || (tc.wantIs != nil && !errors.Is(err, tc.wantIs)) {
				t.Fatalf("err = %v, want %v", err, tc.wantIs)
			}
			if got := strings.Join(h1.calls, ","); got != "enter,exit" {
				t.Fatalf("hook1 calls = %s, want enter,exit", got)
			}
			if got := strings.Join(h2.calls, ","); got != "enter,exit" {
				t.Fatalf("hook2 calls = %s, want enter,exit", got)
			}
			if e := al.last(); e.Result != audit.ResultError {
				t.Fatalf("audit = %+v", e)
			}
		})
	}
}

func TestExpireDoesNotWipeExtendedOrLockedWindow(t *testing.T) {
	ctx := context.Background()
	t.Run("extended after listing", func(t *testing.T) {
		s, st, al, h, id := newService(t)
		past := now.Add(-time.Minute)
		extended := now.Add(time.Hour)
		st.servers[id].until = &past
		st.onList = func() {
			st.mu.Lock()
			st.servers[id].until = &extended
			st.mu.Unlock()
		}
		n, err := s.ExpireOnce(ctx)
		if err != nil || n != 0 {
			t.Fatalf("expired %d, %v, want 0", n, err)
		}
		if st.servers[id].until == nil || !st.servers[id].until.Equal(extended) {
			t.Fatalf("extended window wiped: %v", st.servers[id].until)
		}
		if len(h.calls) != 0 || len(al.entries) != 0 {
			t.Fatalf("unexpected hooks=%v audit=%v", h.calls, al.entries)
		}
	})

	t.Run("skipped while server locked by Set", func(t *testing.T) {
		s, st, al, h, id := newService(t)
		past := now.Add(-time.Minute)
		st.servers[id].until = &past
		unlock, err := s.lockServer(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		n, err := s.ExpireOnce(ctx)
		if err != nil || n != 0 {
			t.Fatalf("expired %d, %v, want 0", n, err)
		}
		if st.servers[id].until == nil || !st.servers[id].until.Equal(past) {
			t.Fatalf("locked window modified: %v", st.servers[id].until)
		}
		if len(h.calls) != 0 || len(al.entries) != 0 {
			t.Fatalf("unexpected hooks=%v audit=%v", h.calls, al.entries)
		}
	})
}

func TestConfigValidate(t *testing.T) {
	c := DefaultConfig()
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.MaxDuration.Duration = time.Second
	if err := c.Validate(); err == nil {
		t.Fatal("invalid config accepted")
	}
}

type fnHook struct {
	enter func(context.Context, uuid.UUID) error
	exit  func(context.Context, uuid.UUID) error
}

func (h fnHook) Enter(ctx context.Context, id uuid.UUID) error {
	if h.enter != nil {
		return h.enter(ctx, id)
	}
	return nil
}

func (h fnHook) Exit(ctx context.Context, id uuid.UUID) error {
	if h.exit != nil {
		return h.exit(ctx, id)
	}
	return nil
}

func TestAuditWriteDetachedTimeoutAndErrorLogging(t *testing.T) {
	var logs bytes.Buffer
	id := uuid.New()
	st := &fakeStore{servers: map[uuid.UUID]*srv{id: {name: "web1"}}}
	var (
		gotCtxErr   error
		hasDeadline bool
		gotDeadline time.Time
	)
	al := &fakeAudit{
		err: errors.New("audit db down"),
		onWrite: func(ctx context.Context, _ audit.Entry) {
			gotCtxErr = ctx.Err()
			gotDeadline, hasDeadline = ctx.Deadline()
		},
	}
	s, err := New(st, al, DefaultConfig(), slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = s.Set(ctx, Actor{Name: "alice\x00"}, id, now.Add(time.Hour), "patching")
	if gotCtxErr != nil {
		t.Fatalf("audit ctx was canceled: %v", gotCtxErr)
	}
	if !hasDeadline || time.Until(gotDeadline) <= 0 || time.Until(gotDeadline) > auditWriteTimeout+time.Second {
		t.Fatalf("unexpected audit deadline: has=%v remaining=%v", hasDeadline, time.Until(gotDeadline))
	}
	out := logs.String()
	for _, want := range []string{"audit maintenance change failed", "action=server.maintenance.set", "target_id=" + id.String(), "actor=alice", "result=error", "audit db down"} {
		if !strings.Contains(out, want) {
			t.Fatalf("log missing %q:\n%s", want, out)
		}
	}
	logs.Reset()
	_, _ = s.Set(ctx, Actor{Name: "alice"}, id, now.Add(-time.Minute), "patching")
	if !strings.Contains(logs.String(), "result=denied") {
		t.Fatalf("expected result=denied in audit error log:\n%s", logs.String())
	}
}

func TestAuditAndStoreSanitizeNULAndInvalidUTF8(t *testing.T) {
	s, st, al, _, id := newService(t)
	st.servers[id].name = "web\x00\xff"
	s.AddHook(fnHook{enter: func(context.Context, uuid.UUID) error {
		return errors.New("boom\x00\xff" + strings.Repeat("é", 300))
	}})
	actor := Actor{Name: "ali\x00ce\xff", IP: "127.0.0.1\x00\xfe"}
	_, err := s.Set(context.Background(), actor, id, now.Add(time.Hour), "patching")
	if !errors.Is(err, ErrHook) {
		t.Fatalf("err = %v", err)
	}
	e := al.last()
	if !textutil.IsClean(e.Actor) || !textutil.IsClean(e.IP) || !textutil.IsClean(e.Error) {
		t.Fatalf("dirty audit entry: %+v", e)
	}
	if !utf8.ValidString(e.Error) || len(e.Error) > 500 {
		t.Fatalf("bad truncated error: len=%d valid=%v", len(e.Error), utf8.ValidString(e.Error))
	}
	name, _ := e.Details["name"].(string)
	if !textutil.IsClean(name) {
		t.Fatalf("dirty details name: %q", name)
	}

	// Verify MaintenanceSetBy is cleaned on successful Set.
	s2, st2, al2, _, id2 := newService(t)
	w, err := s2.Set(context.Background(), actor, id2, now.Add(time.Hour), "patching")
	if err != nil {
		t.Fatal(err)
	}
	if !textutil.IsClean(w.SetBy) || !textutil.IsClean(st2.servers[id2].by) || !textutil.IsClean(al2.last().Actor) {
		t.Fatalf("dirty set_by: window=%q store=%q audit=%q", w.SetBy, st2.servers[id2].by, al2.last().Actor)
	}
}

func TestHookPanicSafety(t *testing.T) {
	t.Run("AddHook ignores nil", func(t *testing.T) {
		s, _, _, _, id := newService(t)
		s.AddHook(nil)
		if _, err := s.Set(context.Background(), Actor{Name: "alice"}, id, now.Add(time.Hour), "patching"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("enter panic rolls back prior hooks and audits error", func(t *testing.T) {
		s, st, al, h1, id := newService(t)
		s.AddHook(fnHook{enter: func(context.Context, uuid.UUID) error {
			panic("drain boom\x00\xff")
		}})
		_, err := s.Set(context.Background(), Actor{Name: "alice"}, id, now.Add(time.Hour), "patching")
		if !errors.Is(err, ErrHook) {
			t.Fatalf("err = %v, want ErrHook", err)
		}
		if got := strings.Join(h1.calls, ","); got != "enter,exit" {
			t.Fatalf("h1 calls = %s, want enter,exit", got)
		}
		if st.servers[id].until != nil {
			t.Fatal("window set despite hook panic")
		}
		if e := al.last(); e.Result != audit.ResultError || !textutil.IsClean(e.Error) {
			t.Fatalf("audit = %+v", e)
		}
	})

	t.Run("exit panic on clear runs remaining hooks and audits error", func(t *testing.T) {
		s, _, al, h1, id := newService(t)
		s.AddHook(fnHook{exit: func(context.Context, uuid.UUID) error {
			panic("uncordon boom")
		}})
		if _, err := s.Set(context.Background(), Actor{Name: "alice"}, id, now.Add(time.Hour), "patching"); err != nil {
			t.Fatal(err)
		}
		err := s.Clear(context.Background(), Actor{Name: "bob"}, id)
		if !errors.Is(err, ErrHook) {
			t.Fatalf("err = %v, want ErrHook", err)
		}
		if got := strings.Join(h1.calls, ","); got != "enter,exit" {
			t.Fatalf("h1 calls = %s, want enter,exit", got)
		}
		if e := al.last(); e.Result != audit.ResultError || !strings.Contains(e.Error, "uncordon boom") {
			t.Fatalf("audit = %+v", e)
		}
	})

	t.Run("rollback exit panic does not skip earlier rollback", func(t *testing.T) {
		s, _, _, h1, id := newService(t)
		s.AddHook(fnHook{exit: func(context.Context, uuid.UUID) error {
			panic("rollback panic")
		}})
		s.AddHook(fnHook{enter: func(context.Context, uuid.UUID) error {
			return errors.New("third failed")
		}})
		_, err := s.Set(context.Background(), Actor{Name: "alice"}, id, now.Add(time.Hour), "patching")
		if !errors.Is(err, ErrHook) {
			t.Fatalf("err = %v", err)
		}
		if got := strings.Join(h1.calls, ","); got != "enter,exit" {
			t.Fatalf("h1 calls = %s, want enter,exit", got)
		}
	})

	t.Run("expire continues after exit hook panic", func(t *testing.T) {
		s, st, al, _, id1 := newService(t)
		id2 := uuid.New()
		past := now.Add(-time.Minute)
		st.servers[id1].until = &past
		st.servers[id2] = &srv{name: "web2", until: &past}
		panicked := false
		s.hooks = []Hook{fnHook{exit: func(context.Context, uuid.UUID) error {
			if !panicked {
				panicked = true
				panic("expire boom")
			}
			return nil
		}}}
		n, err := s.ExpireOnce(context.Background())
		if err != nil || n != 2 {
			t.Fatalf("expired = %d, err = %v, want 2, nil", n, err)
		}
		if st.servers[id1].until != nil || st.servers[id2].until != nil {
			t.Fatal("expired servers were not both cleared")
		}
		if len(al.entries) != 2 {
			t.Fatalf("audit entries = %d, want 2", len(al.entries))
		}
	})
}

func TestHookCancellationSafety(t *testing.T) {
	t.Run("set cancels before second hook and rolls back first", func(t *testing.T) {
		s, st, al, _, id := newService(t)
		ctx, cancel := context.WithCancel(context.Background())
		var calls []string
		var rollbackCtxErr error
		s.hooks = []Hook{
			fnHook{
				enter: func(context.Context, uuid.UUID) error {
					calls = append(calls, "enter1")
					cancel()
					return nil
				},
				exit: func(c context.Context, _ uuid.UUID) error {
					calls = append(calls, "exit1")
					rollbackCtxErr = c.Err()
					return nil
				},
			},
			fnHook{
				enter: func(context.Context, uuid.UUID) error {
					calls = append(calls, "enter2")
					return nil
				},
			},
		}
		_, err := s.Set(ctx, Actor{Name: "alice"}, id, now.Add(time.Hour), "patching")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if got := strings.Join(calls, ","); got != "enter1,exit1" {
			t.Fatalf("calls = %s, want enter1,exit1", got)
		}
		if rollbackCtxErr != nil {
			t.Fatalf("rollback ran with canceled ctx: %v", rollbackCtxErr)
		}
		if st.servers[id].until != nil {
			t.Fatal("window set despite cancellation")
		}
		if e := al.last(); e.Result != audit.ResultError {
			t.Fatalf("audit = %+v", e)
		}
	})

	t.Run("clear skips remaining exit hooks on canceled context", func(t *testing.T) {
		s, st, al, _, id := newService(t)
		future := now.Add(time.Hour)
		st.servers[id].until = &future
		ctx, cancel := context.WithCancel(context.Background())
		var calls []string
		s.hooks = []Hook{
			fnHook{exit: func(context.Context, uuid.UUID) error {
				calls = append(calls, "exit0")
				return nil
			}},
			fnHook{exit: func(context.Context, uuid.UUID) error {
				calls = append(calls, "exit1")
				cancel()
				return nil
			}},
		}
		err := s.Clear(ctx, Actor{Name: "bob"}, id)
		if !errors.Is(err, ErrHook) || !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want ErrHook+Canceled", err)
		}
		if got := strings.Join(calls, ","); got != "exit1" {
			t.Fatalf("calls = %s, want exit1", got)
		}
		if e := al.last(); e.Result != audit.ResultError {
			t.Fatalf("audit = %+v", e)
		}
	})
}

type panicStore struct {
	*fakeStore
	panicOnSet   bool
	panicOnClear bool
}

func (p *panicStore) SetServerMaintenance(ctx context.Context, arg sqlc.SetServerMaintenanceParams) (sqlc.SetServerMaintenanceRow, error) {
	if p.panicOnSet {
		panic("store set panic")
	}
	return p.fakeStore.SetServerMaintenance(ctx, arg)
}

func (p *panicStore) ClearServerMaintenance(ctx context.Context, id uuid.UUID) (sqlc.ClearServerMaintenanceRow, error) {
	if p.panicOnClear {
		panic("store clear panic")
	}
	return p.fakeStore.ClearServerMaintenance(ctx, id)
}

func TestStorePanicStillAuditsError(t *testing.T) {
	id := uuid.New()
	base := &fakeStore{servers: map[uuid.UUID]*srv{id: {name: "web1"}}}
	ps := &panicStore{fakeStore: base, panicOnSet: true, panicOnClear: true}
	al := &fakeAudit{}
	s, err := New(ps, al, DefaultConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }

	expectPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if r := recover(); r == nil {
				t.Fatalf("%s: expected panic", name)
			}
			if e := al.last(); e.Result != audit.ResultError || !strings.Contains(e.Error, "panic:") {
				t.Fatalf("%s: audit = %+v, want error panic", name, e)
			}
		}()
		fn()
	}
	expectPanic("Set", func() {
		_, _ = s.Set(context.Background(), Actor{Name: "alice"}, id, now.Add(time.Hour), "patching")
	})
	expectPanic("Clear", func() {
		_ = s.Clear(context.Background(), Actor{Name: "bob"}, id)
	})
	past := now.Add(-time.Minute)
	base.servers[id].until = &past
	expectPanic("ExpireOnce", func() {
		_, _ = s.ExpireOnce(context.Background())
	})
}

type expiringFakeStore struct {
	*fakeStore
	onBeforeExpire func(id uuid.UUID)
	expireCalls    int
	lastAt         time.Time
}

func (f *expiringFakeStore) ExpireServerMaintenance(_ context.Context, id uuid.UUID, at time.Time) (sqlc.ClearServerMaintenanceRow, error) {
	if f.onBeforeExpire != nil {
		f.onBeforeExpire(id)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expireCalls++
	f.lastAt = at
	s, err := f.get(id)
	if err != nil {
		return sqlc.ClearServerMaintenanceRow{}, err
	}
	if s.until == nil || s.until.After(at) {
		return sqlc.ClearServerMaintenanceRow{}, pgx.ErrNoRows
	}
	s.until, s.reason, s.by = nil, "", ""
	return sqlc.ClearServerMaintenanceRow{ID: id, Name: s.name}, nil
}

func TestExpireServerConditionalTOCTOU(t *testing.T) {
	id := uuid.New()
	past := now.Add(-time.Minute)
	extended := now.Add(time.Hour)
	base := &fakeStore{servers: map[uuid.UUID]*srv{id: {name: "web1", until: &past, reason: "old"}}}
	st := &expiringFakeStore{
		fakeStore: base,
		onBeforeExpire: func(sid uuid.UUID) {
			// Another panel instance extends the window between GetServerMaintenance and expire.
			base.mu.Lock()
			base.servers[sid].until = &extended
			base.servers[sid].reason = "extended"
			base.mu.Unlock()
		},
	}
	al := &fakeAudit{}
	exitCalls := 0
	s, err := New(st, al, DefaultConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }
	s.AddHook(fnHook{exit: func(context.Context, uuid.UUID) error {
		exitCalls++
		return nil
	}})

	n, err := s.ExpireOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 || exitCalls != 0 || st.expireCalls != 1 || !st.lastAt.Equal(now) {
		t.Fatalf("n=%d exitCalls=%d expireCalls=%d lastAt=%v", n, exitCalls, st.expireCalls, st.lastAt)
	}
	if base.servers[id].until == nil || !base.servers[id].until.Equal(extended) {
		t.Fatalf("extended window wiped: %+v", base.servers[id])
	}
	if len(al.entries) != 0 {
		t.Fatalf("unexpected audit written for skipped expire: %+v", al.entries)
	}
}

type fakeDBRow struct {
	scan func(dest ...any) error
}

func (r fakeDBRow) Scan(dest ...any) error { return r.scan(dest...) }

type fakeDBTX struct {
	sqlc.DBTX
	gotSQL  string
	gotArgs []any
	rowErr  error
}

func (d *fakeDBTX) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	d.gotSQL = sql
	d.gotArgs = args
	return fakeDBRow{scan: func(dest ...any) error {
		return d.rowErr
	}}
}

func TestExpireServerSetDBConditionalQuery(t *testing.T) {
	id := uuid.New()
	past := now.Add(-time.Minute)
	st := &fakeStore{servers: map[uuid.UUID]*srv{id: {name: "web1", until: &past}}}
	al := &fakeAudit{}
	s, err := New(st, al, DefaultConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }
	fdb := &fakeDBTX{rowErr: pgx.ErrNoRows}
	s.SetDB(fdb)

	n, err := s.ExpireOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("n = %d, want 0", n)
	}
	if !strings.Contains(fdb.gotSQL, "maintenance_until <= $2") {
		t.Fatalf("unexpected SQL: %s", fdb.gotSQL)
	}
	if len(fdb.gotArgs) != 2 || fdb.gotArgs[0] != id || fdb.gotArgs[1] != now {
		t.Fatalf("unexpected args: %+v", fdb.gotArgs)
	}
	if len(al.entries) != 0 {
		t.Fatalf("unexpected audit written: %+v", al.entries)
	}
}

func TestLockMapCleanupAndConcurrency(t *testing.T) {
	st := &fakeStore{servers: map[uuid.UUID]*srv{}}
	al := &fakeAudit{}
	s, err := New(st, al, DefaultConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }

	ids := make([]uuid.UUID, 20)
	for i := range ids {
		ids[i] = uuid.New()
		st.servers[ids[i]] = &srv{name: "srv"}
	}

	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(2)
		go func(serverID uuid.UUID) {
			defer wg.Done()
			_, _ = s.Set(context.Background(), Actor{Name: "alice"}, serverID, now.Add(time.Hour), "patching")
		}(id)
		go func(serverID uuid.UUID) {
			defer wg.Done()
			_ = s.Clear(context.Background(), Actor{Name: "bob"}, serverID)
		}(id)
	}
	wg.Wait()

	// Canceled lock wait must also release its refcount.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Set(canceled, Actor{Name: "alice"}, uuid.New(), now.Add(time.Hour), "patching"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	s.lockMu.Lock()
	remaining := len(s.locks)
	s.lockMu.Unlock()
	if remaining != 0 {
		t.Fatalf("lock map leaked %d entries", remaining)
	}
}
