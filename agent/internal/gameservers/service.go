package gameservers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/fsutil"
	"github.com/zenit-hosting-de/zenitdeck/proto/gamecatalog"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Errors.
var (
	ErrNotFound    = errors.New("not found")
	ErrExists      = errors.New("already exists")
	ErrUnsupported = errors.New("not supported")
	ErrBusy        = errors.New("another operation on this instance is running")
)

// UserLookup resolves a system user to uid/gid.
type UserLookup func(name string) (uid, gid int, err error)

// SystemUserLookup uses os/user (reads /etc/passwd).
func SystemUserLookup(name string) (int, int, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, 0, err
	}
	uid, err1 := strconv.Atoi(u.Uid)
	gid, err2 := strconv.Atoi(u.Gid)
	if err1 != nil || err2 != nil {
		return 0, 0, fmt.Errorf("user %s: non-numeric ids", name)
	}
	return uid, gid, nil
}

// Options are the dependencies of Service (tests replace them).
type Options struct {
	Runner    Runner
	Users     UserLookup
	Minecraft *MinecraftSource
	RCON      RCONClient
	WebRCON   RCONClient
	Log       *slog.Logger
	Now       func() time.Time
	// AllowRootUser permits uid/gid 0 for the instance user (tests only).
	AllowRootUser bool
}

// Service implements the gameserver operations.
type Service struct {
	cfg     Config
	catalog *gamecatalog.Catalog
	o       Options
	states  stateStore

	mu    sync.Mutex
	locks map[string]bool
}

// New returns a Service.
func New(cfg Config, o Options) (*Service, error) {
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	cat, err := gamecatalog.Load(cfg.TemplateDir)
	if err != nil {
		return nil, err
	}
	if o.Runner == nil {
		o.Runner = ExecRunner{MaxOutput: cfg.MaxOutputBytes}
	}
	if o.Users == nil {
		o.Users = SystemUserLookup
	}
	if o.Minecraft == nil {
		o.Minecraft = &MinecraftSource{HTTP: NewHTTPClient(cfg.installTimeout()), MaxBytes: cfg.MaxDownloadBytes}
	}
	if o.RCON == nil {
		o.RCON = SourceRCON{Timeout: cfg.rconTimeout()}
	}
	if o.WebRCON == nil {
		o.WebRCON = WebRCON{Timeout: cfg.rconTimeout()}
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Service{cfg: cfg, catalog: cat, o: o, states: stateStore{dir: cfg.StateDir}, locks: map[string]bool{}}, nil
}

// Config returns the effective configuration.
func (s *Service) Config() Config { return s.cfg }

// Catalog returns the templates.
func (s *Service) Catalog() *gamecatalog.Catalog { return s.catalog }

// lock serializes operations on one instance; concurrent operations fail
// fast with ErrBusy instead of queueing behind a long install.
func (s *Service) lock(id string) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locks[id] {
		return nil, fmt.Errorf("%w: %s", ErrBusy, id)
	}
	s.locks[id] = true
	return func() {
		s.mu.Lock()
		delete(s.locks, id)
		s.mu.Unlock()
	}, nil
}

func (s *Service) instanceDir(id string) string { return filepath.Join(s.cfg.Root, id) }
func (s *Service) installDir(id string) string  { return filepath.Join(s.cfg.Root, id, "server") }
func (s *Service) unitPath(id string) string {
	return filepath.Join(s.cfg.UnitDir, gamecatalog.UnitName(id))
}
func (s *Service) socketPath(id string) string {
	return filepath.Join(s.cfg.UnitDir, gamecatalog.SocketUnitName(id))
}
func (s *Service) fifoPath(id string) string    { return filepath.Join(s.cfg.ConsoleDir, id+".fifo") }
func (s *Service) envFilePath(id string) string { return filepath.Join(s.cfg.StateDir, id+".env") }

func (s *Service) builtins(id string) gamecatalog.Builtins {
	d := s.instanceDir(id)
	return gamecatalog.Builtins{InstanceID: id, InstanceDir: d, InstallDir: filepath.Join(d, "server"),
		DataDir: filepath.Join(d, "data"), HomeDir: filepath.Join(d, "home"), Java: s.cfg.JavaPath}
}

func (s *Service) template(id string) (*gamecatalog.Template, error) {
	if err := gamecatalog.ValidateTemplateID(id); err != nil {
		return nil, err
	}
	t, ok := s.catalog.Get(id)
	if !ok {
		return nil, fmt.Errorf("%w: template %q is not known to this agent", ErrNotFound, id)
	}
	return t, nil
}

func (s *Service) checkInstaller(t *gamecatalog.Template) error {
	switch t.Installer {
	case gamecatalog.InstallerSteamCMD:
		if s.cfg.SteamCMDPath == "" {
			return fmt.Errorf("%w: gameservers.steamcmd_path is not configured on this server", ErrUnsupported)
		}
	case gamecatalog.InstallerMinecraft:
		if s.cfg.JavaPath == "" {
			return fmt.Errorf("%w: gameservers.java_path is not configured on this server", ErrUnsupported)
		}
	}
	return nil
}

// ValidateAction checks a GameserverAction without side effects.
func (s *Service) ValidateAction(a *agentv1.GameserverAction) error {
	id := ""
	switch op := a.GetOp().(type) {
	case *agentv1.GameserverAction_Install:
		id = op.Install.GetInstanceId()
		t, err := s.template(op.Install.GetTemplateId())
		if err != nil {
			return err
		}
		if err := gamecatalog.ValidateVersion(op.Install.GetVersion()); err != nil {
			return err
		}
		if err := t.ValidateValues(op.Install.GetSettings()); err != nil {
			return err
		}
	case *agentv1.GameserverAction_Update:
		id = op.Update.GetInstanceId()
		if err := gamecatalog.ValidateVersion(op.Update.GetVersion()); err != nil {
			return err
		}
	case *agentv1.GameserverAction_Start:
		id = op.Start.GetInstanceId()
	case *agentv1.GameserverAction_Stop:
		id = op.Stop.GetInstanceId()
	case *agentv1.GameserverAction_Restart:
		id = op.Restart.GetInstanceId()
	case *agentv1.GameserverAction_Uninstall:
		id = op.Uninstall.GetInstanceId()
	case *agentv1.GameserverAction_Status:
		id = op.Status.GetInstanceId()
	case *agentv1.GameserverAction_ConsoleCommand:
		id = op.ConsoleCommand.GetInstanceId()
		if err := gamecatalog.ValidateConsoleCommand(op.ConsoleCommand.GetCommand(), s.cfg.MaxCommandBytes); err != nil {
			return err
		}
	case *agentv1.GameserverAction_Configure:
		id = op.Configure.GetInstanceId()
		if len(op.Configure.GetSet())+len(op.Configure.GetUnset()) == 0 {
			return fmt.Errorf("%w: nothing to change", gamecatalog.ErrInvalid)
		}
		if len(op.Configure.GetUnset()) > gamecatalog.MaxSettings {
			return fmt.Errorf("%w: too many settings", gamecatalog.ErrInvalid)
		}
	case *agentv1.GameserverAction_BuildInfo:
		id = op.BuildInfo.GetInstanceId()
	case *agentv1.GameserverAction_Console:
		id = op.Console.GetInstanceId()
		if op.Console.GetTailLines() > 1000 {
			return fmt.Errorf("%w: tail_lines must be at most 1000", gamecatalog.ErrInvalid)
		}
	case *agentv1.GameserverAction_List:
		return nil
	default:
		return errors.New("gameserver action without operation")
	}
	return gamecatalog.ValidateInstanceID(id)
}

func (s *Service) run(ctx context.Context, timeout time.Duration, c Command) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	r, err := s.o.Runner.Run(ctx, c)
	if err != nil {
		return r, fmt.Errorf("%s: %w", filepath.Base(c.Path), err)
	}
	return r, nil
}

func (s *Service) runOK(ctx context.Context, c Command) error {
	r, err := s.run(ctx, s.cfg.commandTimeout(), c)
	if err != nil {
		return err
	}
	if r.ExitCode != 0 {
		return commandError(c, r)
	}
	return nil
}

func (s *Service) systemctl(ctx context.Context, args ...string) error {
	return s.runOK(ctx, Command{Path: s.cfg.Commands.Systemctl, Args: args})
}

func (s *Service) lookupUser(id string) (int, int, error) {
	uid, gid, err := s.o.Users(gamecatalog.UserName(id))
	if err != nil {
		return 0, 0, err
	}
	if (uid == 0 || gid == 0) && !s.o.AllowRootUser {
		return 0, 0, fmt.Errorf("user %s maps to root", gamecatalog.UserName(id))
	}
	return uid, gid, nil
}

// ---------------------------------------------------------------------------
// Install / update / uninstall
// ---------------------------------------------------------------------------

// Install implements GameserverInstall.
func (s *Service) Install(ctx context.Context, in *agentv1.GameserverInstall, progress func(string)) (*agentv1.GameserverOperationResult, error) {
	id := in.GetInstanceId()
	if err := gamecatalog.ValidateInstanceID(id); err != nil {
		return nil, err
	}
	t, err := s.template(in.GetTemplateId())
	if err != nil {
		return nil, err
	}
	if err := gamecatalog.ValidateVersion(in.GetVersion()); err != nil {
		return nil, err
	}
	if err := s.checkInstaller(t); err != nil {
		return nil, err
	}
	unlock, err := s.lock(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if _, err := s.states.load(id); err == nil {
		return nil, fmt.Errorf("%w: instance %s", ErrExists, id)
	}
	ids, err := s.states.list()
	if err != nil {
		return nil, err
	}
	if len(ids) >= s.cfg.MaxInstances {
		return nil, fmt.Errorf("%w: at most %d instances (gameservers.max_instances)", ErrUnsupported, s.cfg.MaxInstances)
	}
	values, err := t.Resolve(nil, in.GetSettings(), nil)
	if err != nil {
		return nil, err
	}
	if _, err := t.Render(values, s.builtins(id)); err != nil {
		return nil, err
	}
	version := in.GetVersion()
	if version == "" {
		version = t.DefaultVersion
	}
	progress("creating user " + gamecatalog.UserName(id))
	if err := s.createUser(ctx, id); err != nil {
		return nil, err
	}
	uid, gid, err := s.lookupUser(id)
	if err != nil {
		return nil, err
	}
	if err := s.prepareDirs(id, uid, gid); err != nil {
		return nil, err
	}
	now := s.o.Now().UTC()
	st := &State{InstanceID: id, TemplateID: t.ID, TemplateRevision: t.Revision, Version: version,
		Settings: values, Phase: PhaseInstalling, CreatedAt: now, UpdatedAt: now}
	if err := s.states.save(st); err != nil {
		return nil, err
	}
	out, err := s.installGame(ctx, t, st, uid, gid, false, progress)
	if err != nil {
		return &agentv1.GameserverOperationResult{Output: out}, err
	}
	progress("writing configuration and systemd unit")
	if err := s.applyConfig(ctx, t, st, uid, gid); err != nil {
		return nil, err
	}
	if err := s.systemctl(ctx, "enable", gamecatalog.UnitName(id)); err != nil {
		return nil, err
	}
	st.Phase, st.UpdatedAt = PhaseInstalled, s.o.Now().UTC()
	if err := s.states.save(st); err != nil {
		return nil, err
	}
	if in.GetStart() {
		progress("starting " + gamecatalog.UnitName(id))
		if err := s.systemctl(ctx, "start", gamecatalog.UnitName(id)); err != nil {
			return nil, err
		}
	}
	inst, err := s.status(ctx, st, t, false)
	if err != nil {
		return nil, err
	}
	s.o.Log.Info("gameserver installed", "instance", id, "template", t.ID, "version", version)
	return &agentv1.GameserverOperationResult{Instance: inst, Output: out}, nil
}

func (s *Service) createUser(ctx context.Context, id string) error {
	name := gamecatalog.UserName(id)
	if _, _, err := s.o.Users(name); err == nil {
		return fmt.Errorf("%w: system user %s (left over from an earlier instance? remove it first)", ErrExists, name)
	}
	return s.runOK(ctx, Command{Path: s.cfg.Commands.Useradd, Args: []string{
		"--system", "--user-group", "--no-create-home",
		"--home-dir", filepath.Join(s.instanceDir(id), "home"),
		"--shell", s.cfg.Commands.Nologin,
		"--comment", "ZenitDeck gameserver " + id,
		name,
	}})
}

func (s *Service) prepareDirs(id string, uid, gid int) error {
	// The instance users must traverse the root to reach their directory.
	if err := os.MkdirAll(s.cfg.Root, 0o755); err != nil { //nolint:gosec // G301: traversable by the instance users
		return err
	}
	dir := s.instanceDir(id)
	st, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Mkdir(dir, 0o750); err != nil {
			return err
		}
	case err != nil:
		return err
	case !st.IsDir():
		return fmt.Errorf("%s exists and is not a directory", dir)
	default:
		// Kept data of an earlier instance: hand it to the new user.
		if err := chownTree(dir, uid, gid); err != nil {
			return err
		}
	}
	if err := os.Lchown(dir, uid, gid); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o750); err != nil { //nolint:gosec // G302: directory of the instance user and group
		return err
	}
	ifs, err := openInstanceFS(dir, uid, gid)
	if err != nil {
		return err
	}
	defer ifs.Close()
	for _, d := range []string{"server", "data", "home"} {
		if err := ifs.mkdirAll(d); err != nil {
			return err
		}
	}
	return nil
}

// installGame downloads / updates the game files.
func (s *Service) installGame(ctx context.Context, t *gamecatalog.Template, st *State, uid, gid int, validate bool, progress func(string)) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.installTimeout())
	defer cancel()
	switch t.Installer {
	case gamecatalog.InstallerSteamCMD:
		args, err := SteamInstallArgs(s.installDir(st.InstanceID), t.Steam.AppID, st.Version, validate)
		if err != nil {
			return "", err
		}
		progress(fmt.Sprintf("steamcmd app_update %d", t.Steam.AppID))
		c := s.steamCommand(st.InstanceID, uid, gid, args, &lineWriter{fn: progress})
		r, err := s.o.Runner.Run(ctx, c)
		if err != nil {
			return r.Output, fmt.Errorf("steamcmd: %w", err)
		}
		if r.ExitCode != 0 {
			return r.Output, commandError(c, r)
		}
		return r.Output, nil
	case gamecatalog.InstallerMinecraft:
		progress("resolving Minecraft version " + st.Version)
		jar, err := s.o.Minecraft.Resolve(ctx, t.Minecraft, st.Version)
		if err != nil {
			return "", err
		}
		progress(fmt.Sprintf("downloading server.jar %s (%d bytes, sha1 %s)", jar.Version, jar.Size, jar.SHA1))
		ifs, err := openInstanceFS(s.installDir(st.InstanceID), uid, gid)
		if err != nil {
			return "", err
		}
		defer ifs.Close()
		if err := ifs.writeFrom(t.Minecraft.Jar, func(w io.Writer) error {
			return s.o.Minecraft.Download(ctx, t.Minecraft, jar, w)
		}); err != nil {
			return "", err
		}
		st.InstalledVersion = jar.Version
		return fmt.Sprintf("Minecraft server %s installed (sha1 %s verified)\n", jar.Version, jar.SHA1), nil
	}
	return "", fmt.Errorf("%w: installer %q", ErrUnsupported, t.Installer)
}

func (s *Service) steamCommand(id string, uid, gid int, args []string, out io.Writer) Command {
	home := filepath.Join(s.instanceDir(id), "home")
	return Command{
		Path: s.cfg.SteamCMDPath, Args: args, Dir: home,
		Env: []string{"PATH=/usr/local/bin:/usr/bin:/bin:/usr/games", "HOME=" + home, "LANG=C.UTF-8",
			"USER=" + gamecatalog.UserName(id)},
		Credential: &Credential{UID: uint32(uid), GID: uint32(gid)},
		Output:     out,
	}
}

// applyConfig renders config files and units from the state and reloads
// systemd.
func (s *Service) applyConfig(ctx context.Context, t *gamecatalog.Template, st *State, uid, gid int) error {
	r, err := t.Render(st.Settings, s.builtins(st.InstanceID))
	if err != nil {
		return err
	}
	ifs, err := openInstanceFS(s.installDir(st.InstanceID), uid, gid)
	if err != nil {
		return err
	}
	defer ifs.Close()
	for _, f := range r.Files {
		if err := ifs.writeFile(f.Path, f.Content); err != nil {
			return fmt.Errorf("write %s: %w", f.Path, err)
		}
	}
	publicEnv, secretEnv := splitEnvVars(t, r.Env)
	envPath := s.envFilePath(st.InstanceID)
	spec := UnitSpec{InstanceID: st.InstanceID, TemplateID: t.ID, TemplateName: unitSafeName(t.Name),
		User: gamecatalog.UserName(st.InstanceID), Dir: s.instanceDir(st.InstanceID), WorkDir: s.installDir(st.InstanceID),
		Command: r.Command, Args: r.Args, Env: publicEnv, StopSignal: t.Start.StopSignal, StopTimeout: t.Start.StopTimeoutSeconds}
	var envContent string
	if len(secretEnv) > 0 {
		envContent, err = RenderEnvFile(secretEnv)
		if err != nil {
			return err
		}
		spec.EnvironmentFile = envPath
	}
	if t.Console.Type == gamecatalog.ConsoleStdin {
		if err := os.MkdirAll(s.cfg.ConsoleDir, 0o755); err != nil { //nolint:gosec // G301: root-owned, the instance user opens its own pipe
			return err
		}
		spec.ConsoleFIFO = s.fifoPath(st.InstanceID)
		sock, err := RenderSocket(st.InstanceID, spec.ConsoleFIFO)
		if err != nil {
			return err
		}
		if err := fsutil.WriteFileAtomic(s.socketPath(st.InstanceID), []byte(sock), 0o644); err != nil {
			return err
		}
	}
	unit, err := RenderUnit(spec)
	if err != nil {
		return err
	}
	if len(secretEnv) > 0 {
		if err := s.states.ensure(); err != nil {
			return err
		}
		if err := fsutil.WriteFileAtomic(envPath, []byte(envContent), 0o600); err != nil {
			return err
		}
	} else if err := os.Remove(envPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := fsutil.WriteFileAtomic(s.unitPath(st.InstanceID), []byte(unit), 0o644); err != nil {
		return err
	}
	st.TemplateRevision = t.Revision
	return s.systemctl(ctx, "daemon-reload")
}

var (
	unitNameCleanRe   = regexp.MustCompile(`[^A-Za-z0-9 ()._+-]`)
	placeholderNameRe = regexp.MustCompile(`\{\{([^{}|]+)(?:\|[^{}]*)?\}\}`)
	secretEnvNameRe   = regexp.MustCompile(`(?i)(^|_)(PASSWORD|PASSWD|PASS|SECRET|TOKEN|API_KEY|ACCESS_KEY|PRIVATE_KEY|CREDENTIAL|AUTH_KEY)($|_)`)
)

func splitEnvVars(t *gamecatalog.Template, env []gamecatalog.EnvVar) (public, secret []gamecatalog.EnvVar) {
	secretSettings := map[string]bool{}
	for _, k := range t.SecretKeys() {
		secretSettings[k] = true
	}
	for _, e := range env {
		if isSecretEnv(t, secretSettings, e.Name) {
			secret = append(secret, e)
		} else {
			public = append(public, e)
		}
	}
	return public, secret
}

func isSecretEnv(t *gamecatalog.Template, secretSettings map[string]bool, name string) bool {
	if secretEnvNameRe.MatchString(name) {
		return true
	}
	tmpl := t.Start.Env[name]
	for _, m := range placeholderNameRe.FindAllStringSubmatch(tmpl, -1) {
		if secretSettings[m[1]] {
			return true
		}
	}
	return false
}

func unitSafeName(n string) string {
	n = unitNameCleanRe.ReplaceAllString(n, "")
	if len(n) > 128 {
		n = n[:128]
	}
	if n == "" {
		n = "gameserver"
	}
	return n
}

// Update implements GameserverUpdate.
func (s *Service) Update(ctx context.Context, in *agentv1.GameserverUpdate, progress func(string)) (*agentv1.GameserverOperationResult, error) {
	id := in.GetInstanceId()
	if err := gamecatalog.ValidateInstanceID(id); err != nil {
		return nil, err
	}
	if err := gamecatalog.ValidateVersion(in.GetVersion()); err != nil {
		return nil, err
	}
	unlock, err := s.lock(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := s.states.load(id)
	if err != nil {
		return nil, err
	}
	t, err := s.template(st.TemplateID)
	if err != nil {
		return nil, err
	}
	if err := s.checkInstaller(t); err != nil {
		return nil, err
	}
	uid, gid, err := s.lookupUser(id)
	if err != nil {
		return nil, err
	}
	if in.GetVersion() != "" {
		st.Version = in.GetVersion()
	}
	unit := gamecatalog.UnitName(id)
	was, _ := s.unitState(ctx, unit)
	running := was.active == "active" || was.active == "activating"
	if running {
		progress("stopping " + unit)
		if err := s.systemctl(ctx, "stop", unit); err != nil {
			return nil, err
		}
	}
	out, ierr := s.installGame(ctx, t, st, uid, gid, in.GetValidate(), progress)
	if ierr == nil {
		progress("writing configuration and systemd unit")
		ierr = s.applyConfig(ctx, t, st, uid, gid)
	}
	if ierr == nil {
		st.Phase, st.UpdatedAt = PhaseInstalled, s.o.Now().UTC()
		ierr = s.states.save(st)
	}
	if running {
		// Start again even after a failed update: the old files are still
		// in place (SteamCMD / atomic jar replacement).
		progress("starting " + unit)
		if err := s.systemctl(context.WithoutCancel(ctx), "start", unit); err != nil && ierr == nil {
			ierr = err
		}
	}
	if ierr != nil {
		return &agentv1.GameserverOperationResult{Output: out}, ierr
	}
	inst, err := s.status(ctx, st, t, false)
	if err != nil {
		return nil, err
	}
	return &agentv1.GameserverOperationResult{Instance: inst, Output: out}, nil
}

// Uninstall implements GameserverUninstall. It is idempotent and also cleans
// up after a failed installation.
func (s *Service) Uninstall(ctx context.Context, in *agentv1.GameserverUninstall, progress func(string)) (*agentv1.GameserverOperationResult, error) {
	id := in.GetInstanceId()
	if err := gamecatalog.ValidateInstanceID(id); err != nil {
		return nil, err
	}
	unlock, err := s.lock(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	unit := gamecatalog.UnitName(id)
	progress("stopping and disabling " + unit)
	if u, err := s.unitState(ctx, unit); err == nil && u.load != "not-found" {
		if err := s.systemctl(ctx, "disable", "--now", unit); err != nil {
			return nil, err
		}
	}
	if u, err := s.unitState(ctx, gamecatalog.SocketUnitName(id)); err == nil && u.load != "not-found" {
		if err := s.systemctl(ctx, "stop", gamecatalog.SocketUnitName(id)); err != nil {
			return nil, err
		}
	}
	for _, p := range []string{s.unitPath(id), s.socketPath(id), s.envFilePath(id)} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	if err := s.systemctl(ctx, "daemon-reload"); err != nil {
		return nil, err
	}
	name := gamecatalog.UserName(id)
	if _, _, err := s.o.Users(name); err == nil {
		progress("removing user " + name)
		if err := s.runOK(ctx, Command{Path: s.cfg.Commands.Userdel, Args: []string{name}}); err != nil {
			return nil, err
		}
	}
	out := "unit and user removed\n"
	if in.GetRemoveData() {
		dir := s.instanceDir(id)
		progress("removing " + dir)
		st, err := os.Lstat(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return nil, err
		case !st.IsDir():
			return nil, fmt.Errorf("%s is not a directory", dir)
		default:
			if err := os.RemoveAll(dir); err != nil {
				return nil, err
			}
			out += "instance directory removed\n"
		}
	} else {
		out += "instance directory kept: " + s.instanceDir(id) + "\n"
	}
	if err := s.states.remove(id); err != nil {
		return nil, err
	}
	s.o.Log.Info("gameserver uninstalled", "instance", id, "remove_data", in.GetRemoveData())
	return &agentv1.GameserverOperationResult{
		Instance: &agentv1.GameserverInstance{InstanceId: id, State: agentv1.GameserverRunState_GAMESERVER_RUN_STATE_NOT_INSTALLED},
		Output:   out,
	}, nil
}

// ---------------------------------------------------------------------------
// Lifecycle and status
// ---------------------------------------------------------------------------

// Control runs start / stop / restart.
func (s *Service) Control(ctx context.Context, id, verb string) (*agentv1.GameserverInstance, error) {
	if err := gamecatalog.ValidateInstanceID(id); err != nil {
		return nil, err
	}
	switch verb {
	case "start", "stop", "restart":
	default:
		return nil, errors.New("invalid verb")
	}
	unlock, err := s.lock(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := s.states.load(id)
	if err != nil {
		return nil, err
	}
	if st.Phase != PhaseInstalled {
		return nil, fmt.Errorf("%w: instance %s is not installed completely", ErrUnsupported, id)
	}
	t, err := s.template(st.TemplateID)
	if err != nil {
		return nil, err
	}
	if err := s.systemctl(ctx, verb, gamecatalog.UnitName(id)); err != nil {
		return nil, err
	}
	return s.status(ctx, st, t, false)
}

// Status implements GameserverStatusQuery.
func (s *Service) Status(ctx context.Context, id string, players bool) (*agentv1.GameserverInstance, error) {
	st, err := s.states.load(id)
	if err != nil {
		return nil, err
	}
	t, err := s.template(st.TemplateID)
	if err != nil {
		return nil, err
	}
	return s.status(ctx, st, t, players)
}

// List implements GameserverListInstances.
func (s *Service) List(ctx context.Context, players bool) (*agentv1.GameserverInstanceList, error) {
	ids, err := s.states.list()
	if err != nil {
		return nil, err
	}
	sort.Strings(ids)
	out := &agentv1.GameserverInstanceList{}
	for _, id := range ids {
		inst, err := s.Status(ctx, id, players)
		if err != nil {
			s.o.Log.Warn("gameserver status failed", "instance", id, "err", err)
			out.Instances = append(out.Instances, &agentv1.GameserverInstance{InstanceId: id})
			continue
		}
		out.Instances = append(out.Instances, inst)
	}
	return out, nil
}

type unitInfo struct {
	load, active, sub string
	since             time.Time
}

func (s *Service) unitState(ctx context.Context, unit string) (unitInfo, error) {
	c := Command{Path: s.cfg.Commands.Systemctl, Args: []string{"show", unit,
		"--property=LoadState", "--property=ActiveState", "--property=SubState", "--property=ActiveEnterTimestamp"}}
	r, err := s.run(ctx, s.cfg.commandTimeout(), c)
	if err != nil {
		return unitInfo{}, err
	}
	if r.ExitCode != 0 {
		return unitInfo{}, commandError(c, r)
	}
	return parseShow(r.Output), nil
}

func parseShow(out string) unitInfo {
	var u unitInfo
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "LoadState":
			u.load = v
		case "ActiveState":
			u.active = v
		case "SubState":
			u.sub = v
		case "ActiveEnterTimestamp":
			u.since = parseSystemdTime(v)
		}
	}
	return u
}

func parseSystemdTime(v string) time.Time {
	v = strings.TrimSpace(v)
	if v == "" || v == "n/a" {
		return time.Time{}
	}
	if n, ok := strings.CutPrefix(v, "@"); ok {
		if sec, err := strconv.ParseInt(n, 10, 64); err == nil {
			return time.Unix(sec, 0).UTC()
		}
	}
	for _, layout := range []string{"Mon 2006-01-02 15:04:05 MST", "Mon 2006-01-02 15:04:05 -0700"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func runState(u unitInfo) agentv1.GameserverRunState {
	switch {
	case u.load == "not-found":
		return agentv1.GameserverRunState_GAMESERVER_RUN_STATE_NOT_INSTALLED
	case u.active == "active":
		return agentv1.GameserverRunState_GAMESERVER_RUN_STATE_RUNNING
	case u.active == "activating" || u.active == "reloading":
		return agentv1.GameserverRunState_GAMESERVER_RUN_STATE_STARTING
	case u.active == "deactivating":
		return agentv1.GameserverRunState_GAMESERVER_RUN_STATE_STOPPING
	case u.active == "failed":
		return agentv1.GameserverRunState_GAMESERVER_RUN_STATE_FAILED
	case u.active == "inactive":
		return agentv1.GameserverRunState_GAMESERVER_RUN_STATE_STOPPED
	}
	return agentv1.GameserverRunState_GAMESERVER_RUN_STATE_UNSPECIFIED
}

func (s *Service) status(ctx context.Context, st *State, t *gamecatalog.Template, players bool) (*agentv1.GameserverInstance, error) {
	unit := gamecatalog.UnitName(st.InstanceID)
	pub, secretKeys := t.PublicSettings(st.Settings)
	inst := &agentv1.GameserverInstance{
		InstanceId: st.InstanceID, TemplateId: st.TemplateID, Version: st.Version, Settings: pub, SecretKeys: secretKeys,
		Unit: unit, User: gamecatalog.UserName(st.InstanceID), Directory: s.instanceDir(st.InstanceID),
		TemplateRevision: st.TemplateRevision, InstalledBuild: st.InstalledVersion,
	}
	if ports, err := t.ResolvePorts(st.Settings); err == nil {
		for _, p := range ports {
			inst.Ports = append(inst.Ports, &agentv1.GameserverPort{Name: p.Name, Protocol: p.Protocol, Port: p.Port})
		}
	}
	if t.Installer == gamecatalog.InstallerSteamCMD {
		if b, err := s.installedSteamBuild(st, t); err == nil {
			inst.InstalledBuild = b
		}
	}
	if st.Phase != PhaseInstalled {
		inst.State = agentv1.GameserverRunState_GAMESERVER_RUN_STATE_NOT_INSTALLED
		inst.ActiveState = "installing"
		return inst, nil
	}
	u, err := s.unitState(ctx, unit)
	if err != nil {
		return nil, err
	}
	inst.State, inst.ActiveState, inst.SubState = runState(u), u.active, u.sub
	if !u.since.IsZero() && inst.State == agentv1.GameserverRunState_GAMESERVER_RUN_STATE_RUNNING {
		inst.StartedAt = timestamppb.New(u.since)
	}
	if players && inst.State == agentv1.GameserverRunState_GAMESERVER_RUN_STATE_RUNNING && t.Console.PlayersCommand != "" {
		if on, mx, ok := s.players(ctx, st, t); ok {
			inst.PlayersKnown, inst.PlayersOnline, inst.PlayersMax = true, on, mx
		}
	}
	return inst, nil
}

func (s *Service) installedSteamBuild(st *State, t *gamecatalog.Template) (string, error) {
	uid, gid, err := s.lookupUser(st.InstanceID)
	if err != nil {
		return "", err
	}
	ifs, err := openInstanceFS(s.installDir(st.InstanceID), uid, gid)
	if err != nil {
		return "", err
	}
	defer ifs.Close()
	b, err := ifs.readFile(fmt.Sprintf("steamapps/appmanifest_%d.acf", t.Steam.AppID), 256<<10)
	if err != nil {
		return "", err
	}
	return installedBuildID(string(b))
}

// players queries the player count over RCON (best effort).
func (s *Service) players(ctx context.Context, st *State, t *gamecatalog.Template) (uint32, uint32, bool) {
	out, err := s.rcon(ctx, st, t, t.Console.PlayersCommand)
	if err != nil {
		s.o.Log.Debug("gameserver players query failed", "instance", st.InstanceID, "err", err)
		return 0, 0, false
	}
	return parsePlayers(t, st.Settings, out)
}

func parsePlayers(t *gamecatalog.Template, settings map[string]string, out string) (uint32, uint32, bool) {
	c := t.Console
	var online, maxP uint64
	var err error
	switch c.PlayersMode {
	case gamecatalog.PlayersRegex:
		re := c.PlayersRe()
		m := re.FindStringSubmatch(out)
		if m == nil {
			return 0, 0, false
		}
		if online, err = strconv.ParseUint(m[re.SubexpIndex("online")], 10, 32); err != nil {
			return 0, 0, false
		}
		if i := re.SubexpIndex("max"); i >= 0 {
			maxP, _ = strconv.ParseUint(m[i], 10, 32)
		}
	case gamecatalog.PlayersLines:
		lines := 0
		for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
			if strings.TrimSpace(l) != "" {
				lines++
			}
		}
		online = uint64(max(0, lines-c.PlayersSkipLines))
	case gamecatalog.PlayersJSON:
		var m map[string]any
		if json.Unmarshal([]byte(out), &m) != nil {
			return 0, 0, false
		}
		n, ok := m[c.PlayersJSONOnline].(float64)
		if !ok || n < 0 {
			return 0, 0, false
		}
		online = uint64(n)
		if mx, ok := m[c.PlayersJSONMax].(float64); ok && mx >= 0 {
			maxP = uint64(mx)
		}
	default:
		return 0, 0, false
	}
	if maxP == 0 && c.PlayersMaxSetting != "" {
		maxP, _ = strconv.ParseUint(settings[c.PlayersMaxSetting], 10, 32)
	}
	return uint32(min(online, 1<<31)), uint32(min(maxP, 1<<31)), true
}

// ---------------------------------------------------------------------------
// Settings and console
// ---------------------------------------------------------------------------

// Configure implements GameserverConfigure.
func (s *Service) Configure(ctx context.Context, in *agentv1.GameserverConfigure) (*agentv1.GameserverInstance, error) {
	id := in.GetInstanceId()
	if err := gamecatalog.ValidateInstanceID(id); err != nil {
		return nil, err
	}
	unlock, err := s.lock(id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := s.states.load(id)
	if err != nil {
		return nil, err
	}
	if st.Phase != PhaseInstalled {
		return nil, fmt.Errorf("%w: instance %s is not installed completely", ErrUnsupported, id)
	}
	t, err := s.template(st.TemplateID)
	if err != nil {
		return nil, err
	}
	values, err := t.Resolve(st.Settings, in.GetSet(), in.GetUnset())
	if err != nil {
		return nil, err
	}
	uid, gid, err := s.lookupUser(id)
	if err != nil {
		return nil, err
	}
	prev := st.Settings
	st.Settings = values
	if err := s.applyConfig(ctx, t, st, uid, gid); err != nil {
		st.Settings = prev
		return nil, err
	}
	st.UpdatedAt = s.o.Now().UTC()
	if err := s.states.save(st); err != nil {
		return nil, err
	}
	if in.GetRestart() {
		unit := gamecatalog.UnitName(id)
		if u, err := s.unitState(ctx, unit); err == nil && (u.active == "active" || u.active == "activating") {
			if err := s.systemctl(ctx, "restart", unit); err != nil {
				return nil, err
			}
		}
	}
	return s.status(ctx, st, t, false)
}

// ConsoleCommand implements GameserverConsoleCommand.
func (s *Service) ConsoleCommand(ctx context.Context, id, command string) (*agentv1.GameserverConsoleResult, error) {
	if err := gamecatalog.ValidateInstanceID(id); err != nil {
		return nil, err
	}
	if err := gamecatalog.ValidateConsoleCommand(command, s.cfg.MaxCommandBytes); err != nil {
		return nil, err
	}
	st, err := s.states.load(id)
	if err != nil {
		return nil, err
	}
	t, err := s.template(st.TemplateID)
	if err != nil {
		return nil, err
	}
	switch t.Console.Type {
	case gamecatalog.ConsoleRCON, gamecatalog.ConsoleWebRCON:
		out, err := s.rcon(ctx, st, t, command)
		if err != nil {
			return nil, err
		}
		return &agentv1.GameserverConsoleResult{Output: truncateOutput(out, 64<<10)}, nil
	case gamecatalog.ConsoleStdin:
		return &agentv1.GameserverConsoleResult{}, s.writeFIFO(id, command)
	}
	return nil, fmt.Errorf("%w: %s has no remote console", ErrUnsupported, t.Name)
}

func (s *Service) rcon(ctx context.Context, st *State, t *gamecatalog.Template, command string) (string, error) {
	port, err := strconv.Atoi(st.Settings[t.Console.PortSetting])
	if err != nil {
		return "", errors.New("rcon port not set")
	}
	pw := st.Settings[t.Console.PasswordSetting]
	if pw == "" {
		return "", errors.New("rcon password not set")
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.rconTimeout())
	defer cancel()
	if t.Console.Type == gamecatalog.ConsoleWebRCON {
		return s.o.WebRCON.Exec(ctx, port, pw, command)
	}
	return s.o.RCON.Exec(ctx, port, pw, command)
}

// writeFIFO writes one command line to the stdin FIFO of the instance. The
// FIFO is opened without following symlinks and must be a FIFO.
func (s *Service) writeFIFO(id, command string) error {
	f, err := os.OpenFile(s.fifoPath(id), os.O_WRONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("console FIFO: %w (is the instance running?)", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if st.Mode()&fs.ModeNamedPipe == 0 {
		return errors.New("console FIFO is not a FIFO")
	}
	_, err = f.WriteString(command + "\n")
	return err
}

// BuildInfo implements GameserverBuildQuery.
func (s *Service) BuildInfo(ctx context.Context, id string) (*agentv1.GameserverBuildInfo, error) {
	st, err := s.states.load(id)
	if err != nil {
		return nil, err
	}
	t, err := s.template(st.TemplateID)
	if err != nil {
		return nil, err
	}
	if err := s.checkInstaller(t); err != nil {
		return nil, err
	}
	bi := &agentv1.GameserverBuildInfo{InstanceId: id}
	switch t.Installer {
	case gamecatalog.InstallerSteamCMD:
		bi.Source = "steamcmd"
		if b, err := s.installedSteamBuild(st, t); err == nil {
			bi.InstalledBuild = b
		}
		uid, gid, err := s.lookupUser(id)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(ctx, s.cfg.commandTimeout()*5)
		defer cancel()
		c := s.steamCommand(id, uid, gid, SteamInfoArgs(t.Steam.AppID), nil)
		r, err := s.o.Runner.Run(ctx, c)
		if err != nil {
			return nil, fmt.Errorf("steamcmd: %w", err)
		}
		if r.ExitCode != 0 {
			return nil, commandError(c, r)
		}
		if bi.LatestBuild, err = latestBuildID(r.Output, t.Steam.AppID, st.Version); err != nil {
			return nil, err
		}
	case gamecatalog.InstallerMinecraft:
		bi.Source = "minecraft-manifest"
		bi.InstalledBuild = st.InstalledVersion
		if st.Version != "" && st.Version != "latest" {
			// Pinned version: no update unless the operator picks one.
			bi.LatestBuild = st.Version
			break
		}
		latest, err := s.o.Minecraft.Latest(ctx, t.Minecraft)
		if err != nil {
			return nil, err
		}
		bi.LatestBuild = latest
	}
	bi.UpdateAvailable = bi.InstalledBuild != "" && bi.LatestBuild != "" && bi.InstalledBuild != bi.LatestBuild
	return bi, nil
}

// ConsoleTarget returns the journal unit of an instance for the live
// console and whether commands can be sent.
func (s *Service) ConsoleTarget(id string) (unit string, interactive bool, err error) {
	st, err := s.states.load(id)
	if err != nil {
		return "", false, err
	}
	t, err := s.template(st.TemplateID)
	if err != nil {
		return "", false, err
	}
	return gamecatalog.UnitName(id), t.Console.Type != gamecatalog.ConsoleNone, nil
}

func truncateOutput(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) { // do not split a UTF-8 sequence
		n--
	}
	return s[:n] + "\n[truncated]"
}
