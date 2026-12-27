// Package selfupdate replaces the agent binary with a signed release
// downloaded from the panel (signed action "agent_update") and rolls the
// change back when the new binary does not reconnect in time.
//
// # Update
//
//  1. The binary and its raw Ed25519 signature are downloaded from
//     <panel.enroll_url>/releases/agent/<version>/zenitdeck-agent-linux-<arch>
//     (+ ".sig") over HTTPS with the trust rules of the enrollment (system
//     roots or the pinned panel CA). The URL is built by the agent; the panel
//     only names the version.
//  2. The signature is verified against the release key embedded in the
//     running agent (package release); the panel never holds the private
//     key (SECURITY.md 4.10).
//  3. The staged binary must report exactly the requested version
//     ("<binary> version"); a downgrade needs both the signed
//     allow_downgrade flag and the local self_update.allow_downgrade.
//  4. The running binary is copied to <binary>.bak, the update state is
//     written to <state-dir>/self-update.json and a rollback timer is armed:
//     persistent units zenitdeck-agent-rollback-<id>.{timer,service} in
//     /etc/systemd/system (OnActiveSec=<confirm timeout>, enabled, so the
//     timer survives a reboot); the service runs
//     "<binary>.bak self-update-rollback". Without a writable unit directory
//     a transient timer (systemd-run) is used instead.
//  5. The staged binary is renamed over the binary (atomic), the result is
//     reported, and the agent exits with ExitCodeRestart; systemd
//     (Restart=always) starts the new binary.
//
// # Confirmation and rollback
//
// When the new binary has completed its first Welcome with the panel it
// removes the state file, stops the timer and reports an
// agent_update_confirmed event. If it crashes, hangs or cannot reach the
// panel, the timer fires: the old binary (from .bak) claims the state file
// with a rename (so confirmation and rollback can never both win), copies
// .bak back over the binary, records the outcome, removes the rollback units
// and restarts the unit. The restored agent reports agent_update_rolled_back
// after it reconnected. After a reboot inside the confirmation window the
// enabled timer starts again and gives the new binary the full window.
package selfupdate

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/fsutil"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/release"
)

// File names, commands and exit codes.
const (
	// StateFile (in the state directory) describes an unconfirmed update.
	StateFile = "self-update.json"
	// OutcomeFile (in the state directory) keeps the outcome of the last
	// update until it was reported to the panel.
	OutcomeFile = "self-update-outcome.json"
	// RollbackCommand is the agent subcommand the rollback timer runs.
	RollbackCommand = "self-update-rollback"
	// RollbackUnitPrefix prefixes the transient rollback unit.
	RollbackUnitPrefix = "zenitdeck-agent-rollback-"
	// BackupSuffix is appended to the binary path for the previous binary.
	BackupSuffix = ".bak"
	// ExitCodeRestart is the exit status after a replaced binary
	// (EX_TEMPFAIL); systemd restarts the unit with Restart=always or
	// Restart=on-failure.
	ExitCodeRestart = 75
	// RestartDelay is the time between the result of the update action and
	// the exit, so that the result is sent (it is kept in the outbox
	// otherwise and sent by the new binary).
	RestartDelay = 3 * time.Second

	maxSignatureBytes  = 1024
	maxExecOutputBytes = 4096
	versionTimeout     = 30 * time.Second
	commandTimeout     = 30 * time.Second
)

// devReleaseKeySPKISHA256 is the SHA-256 hex digest of the DER-encoded SPKI of
// the committed development key in internal/release/release.pub.
const devReleaseKeySPKISHA256 = "10045a4968b7f2b4397d5a7a3c829592c91c288f0aee8adc541cdc455c1f8b4a"

// Event kinds reported to the panel.
const (
	EventConfirmed  = "agent_update_confirmed"
	EventRolledBack = "agent_update_rolled_back"
	EventFailed     = "agent_update_failed"
)

// Errors.
var (
	ErrPending        = errors.New("an earlier self-update is not confirmed yet")
	ErrDowngrade      = errors.New("downgrade not permitted")
	ErrNotUnderSystem = errors.New("self-update requires the agent to run as a systemd service (rollback timer)")
	ErrBusy           = errors.New("busy: another self-update is running")
	ErrDevReleaseKey  = errors.New("refusing self-update with embedded development release key on non-dev version")
)

// RunFunc runs an external program and returns its combined output.
type RunFunc func(ctx context.Context, name string, args ...string) (string, error)

// ExecRun is the default RunFunc. Programs without a slash are searched in
// the standard system directories only.
func ExecRun(ctx context.Context, name string, args ...string) (string, error) {
	path := name
	if !filepath.IsAbs(name) {
		path = ""
		for _, dir := range []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin", "/usr/local/bin"} {
			p := filepath.Join(dir, name)
			if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
				path = p
				break
			}
		}
		if path == "" {
			return "", fmt.Errorf("%s not found", name)
		}
	}
	cmd := exec.CommandContext(ctx, path, args...) // #nosec G204 -- fixed programs, arguments built by this package
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C"}
	out := &limitedBuffer{max: maxExecOutputBytes}
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	s := out.String()
	if err != nil {
		return s, fmt.Errorf("%s: %w: %s", name, err, firstLine(s))
	}
	return s, nil
}

type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if room := l.max - l.buf.Len(); room < len(p) {
		if room > 0 {
			l.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return l.buf.Write(p)
}

func (l *limitedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func isDevReleaseKey(pub ed25519.PublicKey) bool {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return false
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:]) == devReleaseKeySPKISHA256
}

// Options configures an Updater.
type Options struct {
	Config         Config
	StateDir       string
	CurrentVersion string
	// PanelURL is panel.enroll_url; release files are fetched below it.
	PanelURL string
	// HTTPClient downloads the release (the enrollment trust rules).
	HTTPClient *http.Client
	// PublicKey verifies the release; nil uses the embedded key.
	PublicKey ed25519.PublicKey
	// Arch is the release architecture; "" uses runtime.GOARCH.
	Arch string
	// Run runs systemd-run, systemctl and the staged binary; nil uses ExecRun.
	Run RunFunc
	// Executable returns the running binary; nil uses os.Executable.
	Executable func() (string, error)
	// UnderSystemd reports whether the agent runs as a systemd service;
	// nil checks $INVOCATION_ID.
	UnderSystemd func() bool
	// Restart is called after a successful update; it must make the agent
	// exit with ExitCodeRestart shortly afterwards. Required.
	Restart func()
	// AllowHTTP permits a plain http PanelURL (tests only).
	AllowHTTP bool
	Now       func() time.Time
	Log       *slog.Logger
}

// Request is an update request (signed AgentUpdateAction).
type Request struct {
	Version        string
	AllowDowngrade bool
	// ConfirmTimeout 0 uses self_update.confirm_timeout_seconds; other
	// values are clamped to 60s..1h.
	ConfirmTimeout time.Duration
}

// Result describes a completed update.
type Result struct {
	PreviousVersion  string
	Version          string
	RestartScheduled bool
	SHA256           string
	ConfirmTimeout   time.Duration
}

// Updater performs updates. It is safe for concurrent use; updates are
// serialized.
type Updater struct {
	opts Options
	mu   sync.Mutex
}

// New returns an Updater.
func New(opts Options) (*Updater, error) {
	opts.Config = opts.Config.WithDefaults()
	if err := opts.Config.Validate(); err != nil {
		return nil, err
	}
	if opts.StateDir == "" || !filepath.IsAbs(opts.StateDir) {
		return nil, errors.New("selfupdate: state directory must be an absolute path")
	}
	if opts.Restart == nil {
		return nil, errors.New("selfupdate: Restart is required")
	}
	if opts.Run == nil {
		opts.Run = ExecRun
	}
	if opts.Executable == nil {
		opts.Executable = os.Executable
	}
	if opts.UnderSystemd == nil {
		opts.UnderSystemd = func() bool { return os.Getenv("INVOCATION_ID") != "" }
	}
	if opts.Arch == "" {
		opts.Arch = runtime.GOARCH
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Log == nil {
		opts.Log = slog.New(slog.DiscardHandler)
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{}
	}
	if opts.PublicKey == nil {
		if pub, err := release.PublicKey(); err == nil && isDevReleaseKey(pub) {
			if opts.CurrentVersion != "dev" {
				opts.Log.Error("embedded development release key detected in non-dev build; self-updates will be refused",
					"version", opts.CurrentVersion, "fingerprint", "sha256:"+devReleaseKeySPKISHA256)
			} else {
				opts.Log.Warn("using embedded development release key for self-update verification",
					"version", opts.CurrentVersion, "fingerprint", "sha256:"+devReleaseKeySPKISHA256)
			}
		}
	}
	return &Updater{opts: opts}, nil
}

// Validate checks a request without side effects.
func (u *Updater) Validate(r Request) error {
	if !ValidVersion(r.Version) {
		return fmt.Errorf("invalid version %q", r.Version)
	}
	if r.Version == u.opts.CurrentVersion {
		return nil
	}
	if IsDowngrade(u.opts.CurrentVersion, r.Version) {
		if !r.AllowDowngrade {
			return fmt.Errorf("%w: %s is older than the running %s (allow_downgrade not set)", ErrDowngrade, r.Version, u.opts.CurrentVersion)
		}
		if !u.opts.Config.AllowDowngrade {
			return fmt.Errorf("%w: %s is older than the running %s and self_update.allow_downgrade is off in agent.json",
				ErrDowngrade, r.Version, u.opts.CurrentVersion)
		}
	}
	return nil
}

func (u *Updater) confirmTimeout(d time.Duration) time.Duration {
	if d <= 0 {
		return time.Duration(u.opts.Config.ConfirmTimeoutSeconds) * time.Second
	}
	return min(max(d, MinConfirmTimeoutSeconds*time.Second), MaxConfirmTimeoutSeconds*time.Second)
}

// binaryPath returns the binary to replace.
func (u *Updater) binaryPath() (string, error) {
	p := u.opts.Config.BinaryPath
	if p == "" {
		exe, err := u.opts.Executable()
		if err != nil {
			return "", fmt.Errorf("locate agent binary: %w", err)
		}
		p = exe
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", fmt.Errorf("locate agent binary: %w", err)
	}
	st, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("agent binary %s is not a regular file", resolved)
	}
	return resolved, nil
}

// Update downloads, verifies and installs the requested version. On success
// with RestartScheduled the agent exits shortly afterwards (Restart).
func (u *Updater) Update(ctx context.Context, r Request, progress func(string, uint32)) (Result, error) {
	if progress == nil {
		progress = func(string, uint32) {}
	}
	if !u.mu.TryLock() {
		return Result{}, ErrBusy
	}
	defer u.mu.Unlock()
	if err := u.Validate(r); err != nil {
		return Result{}, err
	}
	res := Result{PreviousVersion: u.opts.CurrentVersion, Version: r.Version}
	if r.Version == u.opts.CurrentVersion {
		return res, nil
	}
	if !u.opts.UnderSystemd() {
		return Result{}, ErrNotUnderSystem
	}
	if _, err := ReadState(u.opts.StateDir); err == nil {
		return Result{}, ErrPending
	} else if !errors.Is(err, os.ErrNotExist) {
		return Result{}, err
	}
	bin, err := u.binaryPath()
	if err != nil {
		return Result{}, err
	}
	pub := u.opts.PublicKey
	if pub == nil {
		if pub, err = release.PublicKey(); err != nil {
			return Result{}, fmt.Errorf("embedded release key: %w", err)
		}
		if isDevReleaseKey(pub) {
			if u.opts.CurrentVersion != "dev" {
				return Result{}, ErrDevReleaseKey
			}
			u.opts.Log.Warn("using embedded development release key for self-update verification",
				"version", u.opts.CurrentVersion, "fingerprint", "sha256:"+devReleaseKeySPKISHA256)
		}
	}

	progress("downloading release "+r.Version, 10)
	dctx, cancel := context.WithTimeout(ctx, time.Duration(u.opts.Config.DownloadTimeoutSeconds)*time.Second)
	data, sig, err := u.download(dctx, r.Version)
	cancel()
	if err != nil {
		return Result{}, err
	}
	progress("verifying signature", 40)
	if err := release.Verify(pub, data, sig); err != nil {
		return Result{}, fmt.Errorf("release %s: %w", r.Version, err)
	}
	sum := sha256.Sum256(data)
	res.SHA256 = hex.EncodeToString(sum[:])

	staged, err := stage(bin, data)
	if err != nil {
		return Result{}, err
	}
	installed := false
	defer func() {
		if !installed {
			_ = os.Remove(staged)
		}
	}()
	progress("checking version of the new binary", 55)
	if err := u.checkVersion(ctx, staged, r.Version); err != nil {
		return Result{}, err
	}

	progress("keeping the previous binary", 65)
	backup := bin + BackupSuffix
	if err := copyFile(bin, backup); err != nil {
		return Result{}, fmt.Errorf("back up the running binary: %w", err)
	}
	timeout := u.confirmTimeout(r.ConfirmTimeout)
	res.ConfirmTimeout = timeout
	id, err := newID()
	if err != nil {
		return Result{}, err
	}
	now := u.opts.Now().UTC()
	st := State{
		ID: id, PreviousVersion: u.opts.CurrentVersion, Version: r.Version, Binary: bin, Backup: backup,
		Unit: u.opts.Config.Unit, SHA256: res.SHA256, StartedAt: now, Deadline: now.Add(timeout),
	}
	if err := WriteState(u.opts.StateDir, st); err != nil {
		return Result{}, err
	}
	progress("arming the rollback timer", 75)
	if err := armRollbackTimer(ctx, u.opts.Run, st, u.opts.StateDir, timeout, u.opts.Log); err != nil {
		_ = RemoveState(u.opts.StateDir)
		u.disarm(ctx, st.ID)
		return Result{}, fmt.Errorf("arm rollback timer: %w", err)
	}
	progress("installing the new binary", 90)
	if err := os.Rename(staged, bin); err != nil {
		u.disarm(ctx, st.ID)
		_ = RemoveState(u.opts.StateDir)
		return Result{}, fmt.Errorf("install new binary: %w", err)
	}
	installed = true
	_ = syncDir(filepath.Dir(bin))
	u.opts.Log.Warn("agent binary replaced; restarting", "version", r.Version, "previous", u.opts.CurrentVersion,
		"sha256", res.SHA256, "confirm_timeout", timeout, "rollback_unit", RollbackUnitPrefix+st.ID)
	res.RestartScheduled = true
	u.opts.Restart()
	return res, nil
}

// ReleaseURL returns the URL of a release file below the panel URL.
func ReleaseURL(panelURL, version, file string) (string, error) {
	base, err := url.Parse(strings.TrimRight(panelURL, "/"))
	if err != nil {
		return "", err
	}
	return base.JoinPath("releases", "agent", version, file).String(), nil
}

// BinaryName returns the release file name of the agent for arch.
func BinaryName(arch string) string { return "zenitdeck-agent-linux-" + arch }

func (u *Updater) download(ctx context.Context, version string) (data, sig []byte, err error) {
	p, err := url.Parse(u.opts.PanelURL)
	if err != nil || p.Host == "" {
		return nil, nil, errors.New("panel.enroll_url is not set")
	}
	if p.Scheme != "https" && (!u.opts.AllowHTTP || p.Scheme != "http") {
		return nil, nil, errors.New("panel.enroll_url must use https")
	}
	name := BinaryName(u.opts.Arch)
	binURL, err := ReleaseURL(u.opts.PanelURL, version, name)
	if err != nil {
		return nil, nil, err
	}
	if sig, err = u.fetch(ctx, binURL+release.SignatureSuffix, maxSignatureBytes); err != nil {
		return nil, nil, err
	}
	if data, err = u.fetch(ctx, binURL, u.opts.Config.MaxBinaryBytes); err != nil {
		return nil, nil, err
	}
	return data, sig, nil
}

func (u *Updater) fetch(ctx context.Context, rawURL string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := u.opts.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: HTTP %d", rawURL, resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return nil, fmt.Errorf("download %s: %d bytes exceed the limit of %d", rawURL, resp.ContentLength, limit)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", rawURL, err)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("download %s: exceeds the limit of %d bytes", rawURL, limit)
	}
	return b, nil
}

// stage writes data to a new executable file next to bin.
func stage(bin string, data []byte) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(bin), "."+filepath.Base(bin)+".new-*")
	if err != nil {
		return "", fmt.Errorf("stage new binary: %w", err)
	}
	name := f.Name()
	fail := func(err error) (string, error) {
		_ = f.Close()
		_ = os.Remove(name)
		return "", fmt.Errorf("stage new binary: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		return fail(err)
	}
	if err := f.Chmod(0o755); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", fmt.Errorf("stage new binary: %w", err)
	}
	return name, nil
}

// checkVersion runs "<staged> version" and compares the reported version.
func (u *Updater) checkVersion(ctx context.Context, staged, want string) error {
	ctx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	out, err := u.opts.Run(ctx, staged, "version")
	if err != nil {
		return fmt.Errorf("new binary does not run: %w", err)
	}
	got := ParseVersionOutput(out)
	if got != want {
		return fmt.Errorf("new binary reports version %q, want %q", got, want)
	}
	return nil
}

// ParseVersionOutput extracts the version from the output of
// "zenitdeck-agent version" ("zenitdeck-agent <version> (commit ...)").
func ParseVersionOutput(out string) string {
	fields := strings.Fields(firstLine(out))
	if len(fields) < 2 || fields[0] != "zenitdeck-agent" {
		return ""
	}
	return fields[1]
}

// RollbackArgs returns the systemd-run arguments of the transient rollback
// timer (fallback when the persistent units cannot be written).
func RollbackArgs(st State, stateDir string, after time.Duration) []string {
	secs := int((after + time.Second - 1) / time.Second)
	return []string{
		"--unit=" + RollbackUnitPrefix + st.ID,
		"--description=ZenitDeck agent self-update rollback " + st.ID,
		fmt.Sprintf("--on-active=%ds", secs),
		"--timer-property=AccuracySec=1s",
		"--",
		st.Backup, RollbackCommand, "--state-dir", stateDir, "--id", st.ID,
	}
}

func (u *Updater) disarm(ctx context.Context, id string) {
	disarm(context.WithoutCancel(ctx), u.opts.Run, id, u.opts.Log)
}

func newID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// copyFile copies src to dst atomically with mode 0755.
func copyFile(src, dst string) error {
	data, err := os.ReadFile(src) // #nosec G304 -- the agent binary
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(dst, data, 0o755)
}

func syncDir(dir string) error {
	d, err := os.Open(dir) // #nosec G304 -- directory of the agent binary
	if err != nil {
		return err
	}
	defer d.Close()
	_ = d.Sync()
	return nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}
