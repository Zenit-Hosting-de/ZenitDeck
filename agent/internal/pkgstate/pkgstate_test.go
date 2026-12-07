package pkgstate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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
