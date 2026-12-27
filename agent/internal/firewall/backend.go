package firewall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/fsutil"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Backend abstracts one firewall implementation. Implementations only touch
// their managed part (nftables table "inet zenitdeck", ufw rules tagged
// "zenitdeck:<id>", firewalld rich rules in the managed priority band).
type Backend interface {
	// Name returns the backend name (BackendNftables, ...).
	Name() string
	// Detect reports whether the backend is installed and whether it is
	// active (enforcing rules).
	Detect(ctx context.Context) (installed, active bool, err error)
	// Get reads the current state. last is the most recently applied
	// ruleset (may be nil); backends that cannot store all attributes
	// natively (firewalld: ids, comments) use it to fill them in.
	Get(ctx context.Context, last *agentv1.FirewallRuleset) (*State, error)
	// Render returns the native representation of a valid (normalized)
	// ruleset, or an error if the backend cannot express it.
	Render(rs *agentv1.FirewallRuleset) (*Plan, error)
	// Apply replaces the managed part with rs.
	Apply(ctx context.Context, rs *agentv1.FirewallRuleset) error
	// Snapshot captures everything Apply may change.
	Snapshot(ctx context.Context) (*Snapshot, error)
	// Restore brings the managed part back to the snapshot.
	Restore(ctx context.Context, s *Snapshot) error
}

// State is the backend state (FirewallState without pending).
type State struct {
	Active  bool
	Managed *agentv1.FirewallRuleset
	Foreign []string
	Raw     string
}

// Plan is the rendered native form of a ruleset.
type Plan struct {
	// Text is shown to the user (nft file, ufw/firewall-cmd commands).
	Text string
	// Commands are the argument arrays Apply runs (without program path).
	Commands [][]string
}

// Snapshot is a JSON-serializable copy of the backend state Apply changes.
type Snapshot struct {
	Backend string    `json:"backend"`
	Taken   time.Time `json:"taken"`
	// Files are copies of configuration files (ufw, firewalld).
	Files []SnapshotFile `json:"files,omitempty"`
	// Text is the native dump of the managed part (nftables table).
	Text string `json:"text,omitempty"`
	// Present is false if the managed part did not exist (nftables).
	Present bool `json:"present"`
}

// SnapshotFile is a file content; Exists=false means the file was absent and
// is removed on restore.
type SnapshotFile struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
	Data   []byte `json:"data,omitempty"`
	Mode   uint32 `json:"mode,omitempty"`
}

// ErrUnsupported is returned by Render for features a backend cannot express.
var ErrUnsupported = errors.New("not supported by the firewall backend")

func unsupported(backend, format string, a ...any) error {
	return fmt.Errorf("%s: %s: %w", backend, fmt.Sprintf(format, a...), ErrUnsupported)
}

// host bundles command execution and file access below sys.Root.
type host struct {
	sys     *pkgmgr.System
	timeout time.Duration
	// workDir is the directory for temporary files (inside the agent state
	// dir, so that commands started via systemd-run can read them).
	workDir string
}

func newHost(sys *pkgmgr.System, cfg Config, workDir string) host {
	if sys == nil {
		sys = pkgmgr.HostSystem()
	}
	return host{sys: sys, timeout: time.Duration(cfg.CommandTimeoutSeconds) * time.Second, workDir: workDir}
}

func (h host) path(p string) string { return filepath.Join(h.sys.Root, p) }

// run runs a program with an argument array (never a shell). Mutating
// commands are marked Isolate so that pkgmgr.SystemdRunRunner can start them
// outside the agent's systemd sandbox.
func (h host) run(ctx context.Context, mutate bool, name string, args ...string) (pkgmgr.Result, error) {
	p, ok := h.sys.LookPath(name)
	if !ok {
		return pkgmgr.Result{}, &pkgmgr.MissingProgramError{Name: name}
	}
	if h.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, h.timeout)
		defer cancel()
	}
	return h.sys.Runner.Run(ctx, pkgmgr.Command{Path: p, Args: args, Isolate: mutate})
}

// runOK is run that also fails on a non-zero exit code.
func (h host) runOK(ctx context.Context, mutate bool, name string, args ...string) (pkgmgr.Result, error) {
	res, err := h.run(ctx, mutate, name, args...)
	if err != nil {
		return res, fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	if res.ExitCode != 0 {
		return res, fmt.Errorf("%s %s: exit code %d: %s", name, strings.Join(args, " "), res.ExitCode, firstLine(res.Stderr+res.Stdout))
	}
	return res, nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

func (h host) readFile(p string) ([]byte, error) { return os.ReadFile(h.path(p)) }

func (h host) snapshotFile(p string) (SnapshotFile, error) {
	fi, err := os.Stat(h.path(p))
	if errors.Is(err, os.ErrNotExist) {
		return SnapshotFile{Path: p}, nil
	}
	if err != nil {
		return SnapshotFile{}, err
	}
	data, err := os.ReadFile(h.path(p))
	if err != nil {
		return SnapshotFile{}, err
	}
	return SnapshotFile{Path: p, Exists: true, Data: data, Mode: uint32(fi.Mode().Perm())}, nil
}

func (h host) restoreFile(f SnapshotFile) error {
	if !filepath.IsAbs(f.Path) || filepath.Clean(f.Path) != f.Path {
		return fmt.Errorf("invalid snapshot path %q", f.Path)
	}
	if !f.Exists {
		err := os.Remove(h.path(f.Path))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	mode := os.FileMode(f.Mode)
	if mode == 0 {
		mode = 0o640
	}
	return fsutil.WriteFileAtomic(h.path(f.Path), f.Data, mode)
}

// writeWork writes a temporary file into the work directory and returns its
// path as seen by commands (relative to sys.Root this is the same host path).
func (h host) writeWork(name string, data []byte) (string, error) {
	if h.workDir == "" {
		return "", errors.New("firewall: no work directory configured")
	}
	if err := os.MkdirAll(h.workDir, 0o700); err != nil {
		return "", err
	}
	p := filepath.Join(h.workDir, name)
	if err := fsutil.WriteFileAtomic(p, data, 0o600); err != nil {
		return "", err
	}
	return p, nil
}

func capRaw(s string, limit int) (string, bool) {
	if limit <= 0 || len(s) <= limit {
		return s, false
	}
	return s[:limit], true
}

// New returns the backend named by cfg.Backend; "auto" detects it (see
// Detect). workDir holds temporary files (e.g. <state dir>/firewall).
func New(ctx context.Context, cfg Config, sys *pkgmgr.System, workDir string) (Backend, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	h := newHost(sys, cfg, workDir)
	switch cfg.Backend {
	case BackendNftables:
		return &Nftables{h: h, persistPath: cfg.NftablesPersistPath}, nil
	case BackendUFW:
		return &UFW{h: h}, nil
	case BackendFirewalld:
		return &Firewalld{h: h, zone: cfg.FirewalldZone}, nil
	case BackendNone:
		return None{}, nil
	}
	return Detect(ctx, cfg, h)
}

// Detect selects the backend in this order: firewalld (running), ufw
// (active), nftables (nft installed), ufw (installed but inactive), none.
// An active higher level frontend always wins over raw nftables, because
// its own rules would otherwise overwrite or conflict with the managed table.
func Detect(ctx context.Context, cfg Config, h host) (Backend, error) {
	fwd := &Firewalld{h: h, zone: cfg.FirewalldZone}
	ufw := &UFW{h: h}
	nft := &Nftables{h: h, persistPath: cfg.NftablesPersistPath}
	if inst, active, err := fwd.Detect(ctx); err == nil && inst && active {
		return fwd, nil
	}
	ufwInst, ufwActive, _ := ufw.Detect(ctx)
	if ufwInst && ufwActive {
		return ufw, nil
	}
	if inst, _, err := nft.Detect(ctx); err == nil && inst {
		return nft, nil
	}
	if ufwInst {
		return ufw, nil
	}
	return None{}, nil
}

// None is the backend of hosts without a supported firewall.
type None struct{}

var errNoBackend = errors.New("no supported firewall (nftables, ufw, firewalld) found")

// Name implements Backend.
func (None) Name() string { return BackendNone }

// Detect implements Backend.
func (None) Detect(context.Context) (bool, bool, error) { return false, false, nil }

// Get implements Backend.
func (None) Get(context.Context, *agentv1.FirewallRuleset) (*State, error) {
	return &State{Managed: &agentv1.FirewallRuleset{}}, nil
}

// Render implements Backend.
func (None) Render(*agentv1.FirewallRuleset) (*Plan, error) { return nil, errNoBackend }

// Apply implements Backend.
func (None) Apply(context.Context, *agentv1.FirewallRuleset) error { return errNoBackend }

// Snapshot implements Backend.
func (None) Snapshot(context.Context) (*Snapshot, error) { return nil, errNoBackend }

// Restore implements Backend.
func (None) Restore(context.Context, *Snapshot) error { return errNoBackend }
