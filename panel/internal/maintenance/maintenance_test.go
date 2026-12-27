package maintenance

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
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
}

func (f *fakeAudit) Write(_ context.Context, e audit.Entry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries = append(f.entries, e)
	return nil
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
