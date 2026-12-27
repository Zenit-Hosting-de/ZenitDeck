package pkgstate

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"
)

type fakeBackend struct {
	name      string
	installed map[string]string
	runErr    error
	exit      int
	deadline  time.Duration
	calls     []string
}

func (f *fakeBackend) Name() string { return f.name }

func (f *fakeBackend) Installed(_ context.Context, names []string) (map[string]string, error) {
	f.calls = append(f.calls, "query "+strings.Join(names, " "))
	out := map[string]string{}
	for _, n := range names {
		out[n] = f.installed[n]
	}
	return out, nil
}

func (f *fakeBackend) Install(ctx context.Context, names []string, onLine func(string)) (pkgmgr.Result, error) {
	if dl, ok := ctx.Deadline(); ok {
		f.deadline = time.Until(dl)
	}
	f.calls = append(f.calls, "install "+strings.Join(names, " "))
	onLine("installing")
	if f.runErr == nil && f.exit == 0 {
		for _, n := range names {
			f.installed[n] = "1.0"
		}
	}
	return pkgmgr.Result{ExitCode: f.exit}, f.runErr
}

func (f *fakeBackend) Remove(_ context.Context, names []string, _ func(string)) (pkgmgr.Result, error) {
	f.calls = append(f.calls, "remove "+strings.Join(names, " "))
	for _, n := range names {
		delete(f.installed, n)
	}
	return pkgmgr.Result{}, nil
}

func newService(b *fakeBackend) *Service {
	s := &Service{Guard: &pkgmgr.Guard{}, Cfg: pkgmgr.DefaultConfig()}
	if b != nil {
		s.Backend = b
	}
	return s
}

func TestValidateEnsure(t *testing.T) {
	tests := []struct {
		name    string
		backend string
		install []string
		remove  []string
		timeout uint32
		ok      bool
	}{
		{"install", "apt", []string{"curl"}, nil, 0, true},
		{"both", "apt", []string{"curl"}, []string{"telnet"}, 600, true},
		{"empty", "apt", nil, nil, 0, false},
		{"overlap", "apt", []string{"curl"}, []string{"curl"}, 0, false},
		{"overlap arch", "apt", []string{"libc6:i386"}, []string{"libc6"}, 0, false},
		{"bad name", "dnf", []string{"a b"}, nil, 0, false},
		{"arch on dnf", "dnf", []string{"x:amd64"}, nil, 0, false},
		{"timeout too large", "apt", []string{"a"}, nil, 240*60 + 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newService(&fakeBackend{name: tt.backend})
			if err := s.ValidateEnsure(tt.install, tt.remove, tt.timeout); (err == nil) != tt.ok {
				t.Errorf("err = %v", err)
			}
		})
	}
	if err := newService(nil).ValidateEnsure([]string{"a"}, nil, 0); !errors.Is(err, pkgmgr.ErrNoManager) {
		t.Errorf("no manager: %v", err)
	}
	if err := newService(nil).ValidateQuery([]string{"a"}); !errors.Is(err, pkgmgr.ErrNoManager) {
		t.Errorf("no manager: %v", err)
	}
}

func TestQuery(t *testing.T) {
	b := &fakeBackend{name: "apt", installed: map[string]string{"curl": "8.0"}}
	got, err := newService(b).Query(context.Background(), []string{"curl", "nginx"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, map[string]string{"curl": "8.0", "nginx": ""}) {
		t.Errorf("got %v", got)
	}
	if _, err := newService(b).Query(context.Background(), []string{"-x"}); err == nil {
		t.Error("invalid name accepted")
	}
}

func TestEnsure(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(s *Service, b *fakeBackend)
		timeout  uint32
		wantErr  error
		upgraded []string
		failed   []string
		reboot   bool
		deadline time.Duration
	}{
		{name: "ok", upgraded: []string{"htop", "telnet"}, reboot: true, deadline: 60 * time.Minute},
		{name: "requested timeout", timeout: 120, upgraded: []string{"htop", "telnet"}, reboot: true, deadline: 2 * time.Minute},
		{name: "busy", setup: func(s *Service, _ *fakeBackend) { _ = s.Guard.TryAcquire("upgrade") }, wantErr: pkgmgr.ErrBusy},
		{name: "reboot pending", setup: func(s *Service, _ *fakeBackend) { s.Guard.SetRebootAt(time.Now().Add(time.Minute)) }, wantErr: pkgmgr.ErrRebootScheduled},
		{name: "install fails", setup: func(_ *Service, b *fakeBackend) { b.exit = 100 }, failed: []string{"htop", "telnet"}, reboot: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &fakeBackend{name: "apt", installed: map[string]string{"telnet": "0.17"}}
			s := newService(b)
			s.RebootStatus = func(context.Context) (*pkgmgr.RebootInfo, error) { return &pkgmgr.RebootInfo{Required: true}, nil }
			if tt.setup != nil {
				tt.setup(s, b)
			}
			var lines []string
			rep, err := s.Ensure(context.Background(), []string{"htop"}, []string{"telnet"}, tt.timeout, func(l string) { lines = append(lines, l) })
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				if len(b.calls) != 0 {
					t.Errorf("calls %v", b.calls)
				}
				return
			}
			if tt.failed == nil && err != nil {
				t.Fatal(err)
			}
			if tt.failed != nil && err == nil {
				t.Fatal("want error")
			}
			if !reflect.DeepEqual(rep.Upgraded, tt.upgraded) || !reflect.DeepEqual(rep.Failed, tt.failed) {
				t.Errorf("upgraded %v failed %v", rep.Upgraded, rep.Failed)
			}
			if rep.RebootRequired != tt.reboot {
				t.Errorf("reboot = %v", rep.RebootRequired)
			}
			if tt.deadline > 0 && (b.deadline > tt.deadline || b.deadline < tt.deadline-time.Minute) {
				t.Errorf("deadline %v, want ~%v", b.deadline, tt.deadline)
			}
			if len(lines) == 0 {
				t.Error("no progress")
			}
			if s.Guard.Running() != "" {
				t.Error("guard not released")
			}
		})
	}
}

func TestNewDetects(t *testing.T) {
	root := t.TempDir()
	for _, p := range []string{"/usr/bin/pacman", "/etc/os-release"} {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("ID=arch\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sys := &pkgmgr.System{Root: root}
	s, err := New(pkgmgr.DefaultConfig(), sys, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.ManagerName() != "pacman" || s.Guard == nil {
		t.Errorf("manager %q", s.ManagerName())
	}
	cfg := pkgmgr.DefaultConfig()
	cfg.Manager = "none"
	if s, err := New(cfg, sys, nil, nil); err != nil || s.ManagerName() != "" {
		t.Errorf("none: %v %q", err, s.ManagerName())
	}
	cfg.Manager = "bogus"
	if _, err := New(cfg, sys, nil, nil); err == nil {
		t.Error("invalid config accepted")
	}
	if (*Service)(nil).ManagerName() != "" {
		t.Error("nil service")
	}
}

func TestNilServiceAndTimeoutBounds(t *testing.T) {
	var nilSvc *Service
	if err := nilSvc.ValidateQuery([]string{"curl"}); !errors.Is(err, pkgmgr.ErrNoManager) {
		t.Fatalf("nil ValidateQuery = %v", err)
	}
	if err := nilSvc.ValidateEnsure([]string{"curl"}, nil, 0); !errors.Is(err, pkgmgr.ErrNoManager) {
		t.Fatalf("nil ValidateEnsure = %v", err)
	}
	if _, err := nilSvc.Query(context.Background(), []string{"curl"}); !errors.Is(err, pkgmgr.ErrNoManager) {
		t.Fatalf("nil Query = %v", err)
	}
	if _, err := nilSvc.Ensure(context.Background(), []string{"curl"}, nil, 0, nil); !errors.Is(err, pkgmgr.ErrNoManager) {
		t.Fatalf("nil Ensure = %v", err)
	}

	// Unvalidated MaxExecTimeoutMinutes values that are non-positive or overflow time.Duration.
	for _, maxMin := range []int{0, -1, int(math.MaxInt64/time.Minute) + 1} {
		s := newService(&fakeBackend{name: "apt"})
		s.Cfg.MaxExecTimeoutMinutes = maxMin
		if err := s.ValidateEnsure([]string{"curl"}, nil, 10); err == nil {
			t.Fatalf("MaxExecTimeoutMinutes=%d accepted", maxMin)
		}
	}
	// 71582789 minutes previously wrapped uint32(max)*60 to 44s, falsely rejecting 60s.
	wrapSvc := newService(&fakeBackend{name: "apt"})
	wrapSvc.Cfg.MaxExecTimeoutMinutes = 71582789
	if err := wrapSvc.ValidateEnsure([]string{"curl"}, nil, 60); err != nil {
		t.Fatalf("MaxExecTimeoutMinutes=71582789 with 60s failed: %v", err)
	}
	s := newService(&fakeBackend{name: "apt"})
	if err := s.ValidateEnsure([]string{"curl"}, nil, math.MaxUint32); err == nil {
		t.Fatal("MaxUint32 timeout accepted")
	}
}

type blockingBackend struct {
	mu      sync.Mutex
	started chan struct{}
	release chan struct{}
	calls   int
	once    sync.Once
}

func (b *blockingBackend) Name() string { return "apt" }
func (b *blockingBackend) Installed(_ context.Context, names []string) (map[string]string, error) {
	out := make(map[string]string, len(names))
	for _, n := range names {
		out[n] = "1.0"
	}
	return out, nil
}
func (b *blockingBackend) Install(ctx context.Context, _ []string, _ func(string)) (pkgmgr.Result, error) {
	b.mu.Lock()
	b.calls++
	b.mu.Unlock()
	b.once.Do(func() { close(b.started) })
	select {
	case <-b.release:
		return pkgmgr.Result{}, nil
	case <-ctx.Done():
		return pkgmgr.Result{ExitCode: 1}, ctx.Err()
	}
}
func (b *blockingBackend) Remove(context.Context, []string, func(string)) (pkgmgr.Result, error) {
	return pkgmgr.Result{}, nil
}

func TestNilGuardSerializesConcurrently(t *testing.T) {
	b := &blockingBackend{started: make(chan struct{}), release: make(chan struct{})}
	s := &Service{Backend: b, Cfg: pkgmgr.DefaultConfig()} // Guard intentionally nil.

	done := make(chan error, 1)
	go func() {
		_, err := s.Ensure(context.Background(), []string{"curl"}, nil, 0, nil)
		done <- err
	}()
	<-b.started

	if _, err := s.Ensure(context.Background(), []string{"htop"}, nil, 0, nil); !errors.Is(err, pkgmgr.ErrBusy) {
		t.Fatalf("concurrent Ensure err = %v, want ErrBusy", err)
	}
	close(b.release)
	if err := <-done; err != nil {
		t.Fatalf("first Ensure err = %v", err)
	}
	if _, err := s.Ensure(context.Background(), []string{"htop"}, nil, 0, nil); err != nil {
		t.Fatalf("subsequent Ensure err = %v", err)
	}
}

func TestContextHandling(t *testing.T) {
	b := &fakeBackend{name: "apt", installed: map[string]string{"curl": "8.0"}}
	s := newService(b)

	// Nil context is handled cleanly.
	var nilCtx context.Context
	if _, err := s.Query(nilCtx, []string{"curl"}); err != nil {
		t.Fatalf("Query(nil) err = %v", err)
	}
	if _, err := s.Ensure(nilCtx, []string{"htop"}, nil, 0, nil); err != nil {
		t.Fatalf("Ensure(nil) err = %v", err)
	}

	// Pre-canceled context returns immediately without calling backend or taking guard.
	b.calls = nil
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Query(canceled, []string{"curl"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Query(canceled) err = %v", err)
	}
	if _, err := s.Ensure(canceled, []string{"htop"}, nil, 0, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Ensure(canceled) err = %v", err)
	}
	if len(b.calls) != 0 || s.Guard.Running() != "" {
		t.Fatalf("calls=%v running=%q after canceled ctx", b.calls, s.Guard.Running())
	}

	// Caller deadline shorter than local timeout wraps context.DeadlineExceeded.
	bb := &blockingBackend{started: make(chan struct{}), release: make(chan struct{})}
	bs := &Service{Backend: bb, Cfg: pkgmgr.DefaultConfig()}
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer shortCancel()
	_, err := bs.Ensure(shortCtx, []string{"curl"}, nil, 600, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline err = %v, want DeadlineExceeded", err)
	}
	if strings.Contains(err.Error(), "after 10m0s") {
		t.Fatalf("misleading local timeout in caller deadline error: %v", err)
	}
}
