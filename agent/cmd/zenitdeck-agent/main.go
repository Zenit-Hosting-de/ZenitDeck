// Command zenitdeck-agent is the ZenitDeck node agent.
//
// Usage:
//
//	zenitdeck-agent enroll --panel <url> --token <tok> --ca <sha256:...> [--config path] [--state-dir dir] [--force]
//	zenitdeck-agent run [--config path] [--state-dir dir]
//	zenitdeck-agent status [--config path] [--state-dir dir] [--json]
//	zenitdeck-agent firewall-rollback --apply-id <id> [--config path] [--state-dir dir]
//	zenitdeck-agent self-update-rollback --id <id> [--state-dir dir]
//	zenitdeck-agent version
//
// Defaults: --config /etc/zenitdeck/agent.json, --state-dir /var/lib/zenitdeck.
// The agent works unprivileged with custom paths (used by tests); in
// production it runs as root under systemd.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/accounts"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	actionsaccounts "github.com/zenit-hosting-de/zenitdeck/agent/internal/actions/accounts"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions/agentupdate"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions/configstate"
	fwactions "github.com/zenit-hosting-de/zenitdeck/agent/internal/actions/firewall"
	k8sactions "github.com/zenit-hosting-de/zenitdeck/agent/internal/actions/k8sprov"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions/packages"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions/services"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/conn"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/conngen"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/enroll"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/firewall"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/identity"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/inventory"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/journal"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/k8sprov"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/metrics"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/nonce"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgmgr"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/pkgstate"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/selfupdate"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/streams"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/sysctl"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/systemd"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/terminal"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/timesync"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/version"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// EnvToken may carry the enrollment token instead of --token, which keeps it
// out of the process list.
const EnvToken = "ZENITDECK_ENROLL_TOKEN" // #nosec G101 -- name of an environment variable, not a credential

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	if errors.Is(err, errRestartForUpdate) {
		// systemd (Restart=always) starts the replaced binary.
		fmt.Fprintln(os.Stderr, "zenitdeck-agent: restarting into the updated binary")
		os.Exit(selfupdate.ExitCodeRestart)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "zenitdeck-agent:", err)
		os.Exit(1)
	}
}

func usage(w io.Writer) {
	fmt.Fprintf(w, `usage:
  zenitdeck-agent enroll --panel <url> --token <token> --ca <sha256:...> [--config path] [--state-dir dir] [--force]
  zenitdeck-agent run [--config path] [--state-dir dir]
  zenitdeck-agent status [--config path] [--state-dir dir] [--json]
  zenitdeck-agent firewall-rollback --apply-id <id> [--config path] [--state-dir dir]
  zenitdeck-agent self-update-rollback --id <id> [--state-dir dir]
  zenitdeck-agent version

defaults: --config %s --state-dir %s
the token may also be passed in $%s
status reads only local files (no network, no changes) and exits non-zero
when the agent has no identity or its certificate has expired
firewall-rollback is started by the fallback timer of a firewall change; it
restores the previous rules if the change is still unconfirmed
self-update-rollback is started by the rollback timer of a self-update; it
restores the previous binary if the new one has not reconnected
`, config.DefaultPath, config.DefaultStateDir, EnvToken)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		usage(stderr)
		return errors.New("missing command")
	}
	switch args[0] {
	case "enroll":
		return cmdEnroll(ctx, args[1:], stdout, stderr)
	case "run":
		return cmdRun(ctx, args[1:], stderr)
	case "status":
		return cmdStatus(args[1:], stdout, stderr, time.Now)
	case firewall.RollbackCommand:
		return cmdFirewallRollback(ctx, args[1:], stderr)
	case selfupdate.RollbackCommand:
		return cmdSelfUpdateRollback(ctx, args[1:], stderr)
	case "version", "--version":
		fmt.Fprintln(stdout, "zenitdeck-agent", version.String())
		return nil
	case "help", "-h", "--help":
		usage(stdout)
		return nil
	}
	usage(stderr)
	return fmt.Errorf("unknown command %q", args[0])
}

// newLogger returns a text logger on w. Under systemd (JOURNAL_STREAM set)
// timestamps are omitted because journald records them itself.
func newLogger(w io.Writer, level slog.Level) *slog.Logger {
	underJournald := os.Getenv("JOURNAL_STREAM") != ""
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if underJournald && len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}))
}

func cmdEnroll(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("enroll", flag.ContinueOnError)
	fs.SetOutput(stderr)
	panelURL := fs.String("panel", "", "panel base URL (https://...)")
	token := fs.String("token", "", "one-time enrollment token (or $"+EnvToken+")")
	ca := fs.String("ca", "", "pinned CA fingerprint (sha256:...)")
	cfgPath := fs.String("config", config.DefaultPath, "path of agent.json")
	stateDir := fs.String("state-dir", config.DefaultStateDir, "state directory")
	force := fs.Bool("force", false, "re-enroll even if an identity exists")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("enroll: unexpected arguments %v", fs.Args())
	}
	if *token == "" {
		*token = os.Getenv(EnvToken)
	}
	if *panelURL == "" || *token == "" || *ca == "" {
		return errors.New("enroll: --panel, --token and --ca are required")
	}
	if err := config.ValidateEnrollURL(*panelURL); err != nil {
		return fmt.Errorf("enroll: --panel: %w", err)
	}
	if !config.ValidFingerprint(*ca) {
		return errors.New(`enroll: --ca must have the form "sha256:<64 hex digits>"`)
	}
	// Read the existing configuration first so a broken file fails before the
	// one-time token is consumed.
	cfg, err := config.LoadForUpdate(*cfgPath)
	if err != nil {
		return err
	}
	store, err := identity.NewStore(*stateDir)
	if err != nil {
		return err
	}
	if store.Enrolled() && !*force {
		return fmt.Errorf("enroll: agent is already enrolled (state in %s); use --force to re-enroll", *stateDir)
	}
	log := newLogger(stderr, slog.LevelInfo)

	inv := inventory.Collector{Limits: inventoryLimits(cfg.Inventory)}.Collect(ctx)
	log.Info("enrolling", "panel", *panelURL, "hostname", inv.GetHostname())
	res, err := enroll.Enroll(ctx, enroll.Options{
		PanelURL:      *panelURL,
		Token:         *token,
		CAFingerprint: *ca,
		Inventory:     inv,
		Store:         store,
	})
	if err != nil {
		return fmt.Errorf("enroll: %w", err)
	}
	cfg.Panel = config.Panel{EnrollURL: *panelURL, AgentEndpoint: res.GatewayEndpoint, CAFingerprint: *ca}
	if err := config.Save(*cfgPath, cfg); err != nil {
		return fmt.Errorf("enroll: write config: %w", err)
	}
	log.Info("enrolled", "agent_id", res.AgentID, "gateway", res.GatewayEndpoint, "cert_not_after", res.CertNotAfter.Format(time.RFC3339))
	fmt.Fprintf(stdout, "enrolled as %s\nconfiguration written to %s\nstart the agent with: zenitdeck-agent run --config %s --state-dir %s\n",
		res.AgentID, *cfgPath, *cfgPath, *stateDir)
	return nil
}

func cmdRun(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", config.DefaultPath, "path of agent.json")
	stateDir := fs.String("state-dir", config.DefaultStateDir, "state directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("run: unexpected arguments %v", fs.Args())
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	level, _ := config.ParseLevel(cfg.Log.Level)
	log := newLogger(stderr, level)
	slog.SetDefault(log)
	for _, key := range cfg.PolicyNotices() {
		log.Warn("capability disabled: the policy in agent.json predates it; set it explicitly to enable it",
			"key", "policy."+key, "config", *cfgPath)
	}

	store, err := identity.NewStore(*stateDir)
	if err != nil {
		return err
	}
	if !store.Enrolled() {
		return fmt.Errorf("run: agent is not enrolled (no identity in %s); run \"zenitdeck-agent enroll\" first", *stateDir)
	}
	nonces, err := nonce.Open(filepath.Join(*stateDir, nonce.DefaultFile))
	if err != nil {
		return err
	}

	clock := conn.NewClock(time.Duration(cfg.Clock.MaxCorrectionSeconds) * time.Second)
	collector := inventory.Collector{Limits: inventoryLimits(cfg.Inventory)}
	dispatcher := actions.NewDispatcher()
	actions.RegisterBuiltin(dispatcher, clock.Now, collector.Collect)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	feat, err := registerFeatures(ctx, cfg, *cfgPath, *stateDir, dispatcher, log)
	if err != nil {
		return err
	}
	defer feat.close()

	// Self-update: a replaced binary ends the process after the result was
	// sent (or stored in the outbox); systemd starts the new binary.
	var restartRequested atomic.Bool
	upd, err := newSelfUpdater(cfg, *stateDir, log, func() {
		time.AfterFunc(selfupdate.RestartDelay, func() {
			restartRequested.Store(true)
			cancel()
		})
	})
	if err != nil {
		return err
	}
	agentupdate.Register(dispatcher, upd)
	confirmer := selfupdate.Startup(ctx, *stateDir, version.Version, nil, log.With("component", "selfupdate"))
	var client *conn.Client

	// Metrics are collected for the whole process lifetime, not per
	// connection, so samples keep buffering while the panel is unreachable.
	metricsInterval := time.Duration(cfg.Metrics.IntervalSeconds) * time.Second
	mopts := metricsOptions(cfg.Metrics, log)
	// Sample times use the panel-corrected clock: the panel validates them
	// against its own clock. Rates use local monotonic deltas.
	mopts.Offset = clock.Offset
	metricsCollector, err := metrics.New(mopts)
	if err != nil {
		return err
	}
	metricsBuf := metrics.NewBuffer(metrics.CapacityFor(metricsInterval, cfg.Metrics.BufferMaxMinutes))

	// Results of actions that finish while the panel is unreachable survive
	// reconnects and restarts in the outbox (ARCHITECTURE.md 3.6).
	outbox, err := conn.OpenOutbox(filepath.Join(*stateDir, conn.OutboxDir),
		cfg.Outbox.MaxEntries, int64(cfg.Outbox.MaxBytes), log.With("component", "outbox"))
	if err != nil {
		return err
	}

	client, err = conn.New(conn.Options{
		Config:          cfg,
		Store:           store,
		Dispatcher:      dispatcher,
		Nonces:          nonces,
		Clock:           clock,
		Inventory:       collector.Collect,
		Version:         version.Version,
		Logger:          log,
		Metrics:         metricsBuf,
		MetricsInterval: metricsInterval,
		MetricsBatchMax: cfg.Metrics.BatchMaxSamples,
		Outbox:          outbox,
		Capabilities:    feat.caps,
		Streams:         feat.streams,
		Generations:     feat.gens,
		OnWelcome: func(ctx context.Context) {
			confirmer.Connected(context.WithoutCancel(ctx), func(kind, message string, attrs map[string]string) bool {
				ok := client.SendEvent(&agentv1.Event{Kind: kind, Message: message, Attributes: attrs})
				log.Info("event", "kind", kind, "message", message, "reported", ok)
				return ok
			})
		},
	})
	if err != nil {
		return err
	}
	feat.events.client.Store(client)
	log.Info("zenitdeck-agent starting", "version", version.Version, "commit", version.Commit,
		"endpoint", cfg.Panel.AgentEndpoint, "actions", dispatcher.Kinds(),
		"metrics_interval", metricsInterval, "metrics_buffer", metricsBuf.Cap())

	metricsDone := make(chan error, 1)
	go func() { metricsDone <- metricsCollector.Run(ctx, metricsInterval, metricsBuf.Push) }()
	if cfg.Policy.Services {
		go reportFailedUnits(ctx, feat.units, client, log)
	}
	if cfg.Policy.Packages && feat.rebootStatus != nil {
		go reportRebootStatus(ctx, cfg.Packages, feat.rebootStatus, client, log)
	}

	err = client.Run(ctx)
	cancel()
	if merr := <-metricsDone; merr != nil {
		log.Error("metrics collector stopped", "err", merr)
	}
	log.Info("zenitdeck-agent stopped")
	if restartRequested.Load() {
		return errRestartForUpdate
	}
	return err
}

// errRestartForUpdate ends "run" after the binary was replaced.
var errRestartForUpdate = errors.New("restart into the updated binary")

// newSelfUpdater creates the updater of the agent_update action. Release
// files are fetched from the panel URL with the trust rules of the
// enrollment (system roots or the pinned panel CA).
func newSelfUpdater(cfg config.Config, stateDir string, log *slog.Logger, restart func()) (*selfupdate.Updater, error) {
	absState, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, err
	}
	hc, err := enroll.NewHTTPClient(cfg.Panel.EnrollURL, cfg.Panel.CAFingerprint, nil)
	if err != nil {
		return nil, fmt.Errorf("self_update: %w", err)
	}
	u, err := selfupdate.New(selfupdate.Options{
		Config: cfg.SelfUpdate, StateDir: absState, CurrentVersion: version.Version, PanelURL: cfg.Panel.EnrollURL,
		HTTPClient: hc, Restart: restart, Log: log.With("component", "selfupdate"),
	})
	if err != nil {
		return nil, fmt.Errorf("self_update: %w", err)
	}
	return u, nil
}

// cmdSelfUpdateRollback runs inside the transient rollback unit of a
// self-update (started from the previous binary, <binary>.bak). It is a
// no-op when the update was confirmed or rolled back already.
func cmdSelfUpdateRollback(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet(selfupdate.RollbackCommand, flag.ContinueOnError)
	fs.SetOutput(stderr)
	stateDir := fs.String("state-dir", config.DefaultStateDir, "state directory")
	id := fs.String("id", "", "id of the pending self-update")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%s: unexpected arguments %v", selfupdate.RollbackCommand, fs.Args())
	}
	if !selfupdate.ValidID(*id) {
		return fmt.Errorf("%s: --id: invalid update id", selfupdate.RollbackCommand)
	}
	log := newLogger(stderr, slog.LevelInfo)
	done, err := selfupdate.Rollback(ctx, *stateDir, *id, nil, nil, log)
	if err != nil {
		return fmt.Errorf("%s: %w", selfupdate.RollbackCommand, err)
	}
	if !done {
		log.Info("nothing to roll back: the self-update was confirmed or rolled back already", "id", *id)
	}
	return nil
}

// features holds the action and stream backends beyond the builtin actions.
type features struct {
	units   *systemd.Manager
	streams *streams.Manager
	caps    *agentv1.Capabilities
	// rebootStatus is nil when the host has no supported package manager.
	rebootStatus pkgmgr.RebootStatusFunc
	// gens numbers the control sessions (shared with the firewall guard).
	gens *conngen.Counter
	// events forwards backend events to the control client once it exists.
	events *eventSink
	// firewall is nil when policy.firewall is off.
	firewall *firewall.Manager
}

func (f *features) close() {
	if f.firewall != nil {
		f.firewall.Close()
	}
	f.streams.CloseAll()
	f.units.Close()
}

// eventSink forwards events of backends that are created before the control
// client (firewall rollbacks). Events raised before the client exists or
// while the panel is unreachable are logged only.
type eventSink struct {
	client atomic.Pointer[conn.Client]
	log    *slog.Logger
}

func (e *eventSink) send(kind, message string, attrs map[string]string) {
	c := e.client.Load()
	ok := c != nil && c.SendEvent(&agentv1.Event{Kind: kind, Message: message, Attributes: attrs})
	e.log.Info("event", "kind", kind, "message", message, "attributes", attrs, "reported", ok)
}

// registerFeatures creates the service, journal, package, configuration
// state and terminal backends and registers their action and stream
// handlers. Backends connect lazily (D-Bus, package manager runs), so a host
// without systemd or a package manager still starts; the affected actions
// fail with an error result.
func registerFeatures(ctx context.Context, cfg config.Config, cfgPath, stateDir string, d *actions.Dispatcher, log *slog.Logger) (*features, error) {
	units, err := systemd.New(cfg.Services.Systemd, nil)
	if err != nil {
		return nil, fmt.Errorf("services.systemd: %w", err)
	}
	jr, err := journal.New(cfg.Services.Journal, nil)
	if err != nil {
		units.Close()
		return nil, fmt.Errorf("services.journal: %w", err)
	}
	services.Register(d, units, jr)

	streamMgr, err := streams.NewManager(cfg.Services.Streams, log.With("component", "streams"))
	if err != nil {
		units.Close()
		return nil, fmt.Errorf("services.streams: %w", err)
	}
	streamMgr.Register(agentv1.StreamPurpose_STREAM_PURPOSE_LOG_FOLLOW, streams.LogFollowHandler{Journal: jr})
	f := &features{units: units, streams: streamMgr, gens: &conngen.Counter{}, events: &eventSink{log: log.With("component", "events")}}

	term, err := terminal.New(cfg.Services.Terminal, cfg.Policy.TerminalUsers, log.With("component", "terminal"))
	if err != nil {
		f.close()
		return nil, fmt.Errorf("services.terminal: %w", err)
	}
	term.Register(d, streamMgr)

	pkgCfg := cfg.Packages
	if pkgCfg.Pacman.DBPath == pkgmgr.DefaultConfig().Pacman.DBPath && stateDir != config.DefaultStateDir {
		pkgCfg.Pacman.DBPath = filepath.Join(stateDir, "pacman-db")
	}
	pkgHandler, err := packages.New(pkgCfg, nil)
	if err != nil {
		f.close()
		return nil, fmt.Errorf("packages: %w", err)
	}
	packages.Register(d, pkgHandler)
	if pkgHandler.Manager != nil {
		f.rebootStatus = pkgHandler.Manager.RebootStatus
	}

	sc, err := sysctl.New("/", cfg.Sysctl)
	if err != nil {
		f.close()
		return nil, fmt.Errorf("sysctl: %w", err)
	}
	ts, err := timesync.New(nil, cfg.TimeSync)
	if err != nil {
		f.close()
		return nil, fmt.Errorf("time_sync: %w", err)
	}
	// The package state service shares the guard of the packages handler,
	// so Ensure and upgrades exclude each other.
	ps, err := pkgstate.New(pkgCfg, pkgHandler.Sys, pkgHandler.Rebooter.Guard, pkgHandler.Manager)
	if err != nil {
		f.close()
		return nil, fmt.Errorf("package state: %w", err)
	}
	configstate.Register(d, sc, ts, ps, pkgCfg)

	// Users, sudo and SSH keys: the verifier's policy check (policy.users)
	// gates both action kinds.
	acctMgr, err := accounts.New(cfg.Accounts, accounts.Options{})
	if err != nil {
		f.close()
		return nil, fmt.Errorf("accounts: %w", err)
	}
	actionsaccounts.Register(d, acctMgr)

	// k3s/RKE2 provisioning runs with the plain host runner: the systemd-run
	// runner would put the S3 credentials of etcd snapshots on its command
	// line.
	k8sCfg := cfg.Kubernetes
	if k8sCfg.StateDir == k8sprov.DefaultConfig().StateDir && stateDir != config.DefaultStateDir {
		k8sCfg.StateDir = filepath.Join(stateDir, "k8sprov")
	}
	k8sMgr, err := k8sprov.New(k8sCfg, nil)
	if err != nil {
		f.close()
		return nil, fmt.Errorf("kubernetes: %w", err)
	}
	k8sactions.Register(d, k8sMgr)

	if err := f.registerPhase3(ctx, cfg, stateDir, d, jr, log); err != nil {
		f.close()
		return nil, err
	}

	f.caps = conn.CapabilitiesFromPolicy(cfg.Policy)
	f.caps.PackageManager = pkgHandler.ManagerName()
	if cfg.Policy.Firewall {
		if err := f.registerFirewall(ctx, cfg, cfgPath, stateDir, pkgCfg, d, log); err != nil {
			f.close()
			return nil, err
		}
	}
	log.Info("features", "package_manager", f.caps.GetPackageManager(), "firewall_backend", f.caps.GetFirewallBackend(),
		"services", cfg.Policy.Services, "terminal", cfg.Policy.Terminal, "system", cfg.Policy.System,
		"users", cfg.Policy.Users, "kubernetes", cfg.Policy.Kubernetes, "containers", cfg.Policy.Containers,
		"gameservers", cfg.Policy.Gameservers, "backups", cfg.Policy.Backups, "clustertools", cfg.Policy.ClusterTools,
		"self_update", cfg.Policy.SelfUpdate)
	return f, nil
}

// registerFirewall creates the firewall backend and its rollback guard and
// registers the firewall actions. A change still pending from before a
// restart is rolled back at once (SECURITY.md 4.3).
func (f *features) registerFirewall(ctx context.Context, cfg config.Config, cfgPath, stateDir string, pkgCfg pkgmgr.Config,
	d *actions.Dispatcher, log *slog.Logger,
) error {
	// Mutating firewall commands run outside the agent sandbox (systemd-run)
	// when the agent runs as a hardened service.
	sys, err := pkgmgr.HostSystemFor(pkgCfg)
	if err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	backend, err := firewall.New(ctx, cfg.Firewall, sys, firewall.WorkDir(stateDir))
	if err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	flog := log.With("component", "firewall")
	var fb firewall.Fallback
	if cfg.Firewall.FallbackTimer {
		absCfg, err := filepath.Abs(cfgPath)
		if err != nil {
			return fmt.Errorf("firewall: %w", err)
		}
		absState, err := filepath.Abs(stateDir)
		if err != nil {
			return fmt.Errorf("firewall: %w", err)
		}
		if sf, err := firewall.NewSystemdFallback(sys, cfg.Firewall.AgentBinary, absCfg, absState); err == nil {
			fb = sf
		} else {
			flog.Warn("firewall fallback timer unavailable; only the in-process rollback guards changes", "err", err)
		}
	}
	probe := firewall.NewEnvProbe(cfg.Firewall, sys, cfg.Panel.AgentEndpoint)
	mgr, err := firewall.NewManager(firewall.Options{
		Backend:     backend,
		Config:      cfg.Firewall,
		StateDir:    stateDir,
		Generations: f.gens,
		Env:         probe.Collect,
		Fallback:    fb,
		OnEvent:     f.events.send,
		Logger:      flog,
	})
	if err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	if err := mgr.Start(ctx); err != nil {
		flog.Error("rollback of a firewall change pending from before the restart failed", "err", err)
	}
	f.firewall = mgr
	fwactions.Register(d, mgr)
	f.caps.FirewallBackend = backend.Name()
	return nil
}

// cmdFirewallRollback runs inside the transient fallback unit of a firewall
// change (outside the agent sandbox). It is a no-op when the change was
// confirmed or rolled back already.
func cmdFirewallRollback(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet(firewall.RollbackCommand, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", config.DefaultPath, "path of agent.json")
	stateDir := fs.String("state-dir", config.DefaultStateDir, "state directory")
	applyID := fs.String("apply-id", "", "apply id of the pending change")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%s: unexpected arguments %v", firewall.RollbackCommand, fs.Args())
	}
	if err := firewall.ValidateApplyID(*applyID); err != nil {
		return fmt.Errorf("%s: --apply-id: %w", firewall.RollbackCommand, err)
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	log := newLogger(stderr, slog.LevelInfo)
	done, err := firewall.RunRollbackCLI(ctx, cfg.Firewall, nil, *stateDir, *applyID, log)
	if err != nil {
		return fmt.Errorf("%s: %w", firewall.RollbackCommand, err)
	}
	if done {
		log.Warn("firewall change rolled back by the fallback timer", "apply_id", *applyID)
	} else {
		log.Info("nothing to roll back: the firewall change was confirmed or rolled back already", "apply_id", *applyID)
	}
	return nil
}

// reportFailedUnits sends a unit_failed event for every unit that enters the
// failed state and a unit_recovered event when a reported unit leaves it
// again (alert condition "unit failed"). An event that cannot be delivered
// (panel unreachable) is retried on the next poll while the state still
// differs from what the panel was told. Without the services capability the
// caller does not start it.
func reportFailedUnits(ctx context.Context, units *systemd.Manager, client *conn.Client, log *slog.Logger) {
	units.WatchFailed(ctx, func(_ context.Context, ev systemd.UnitEvent) bool {
		ok := client.SendEvent(unitEvent(ev, client.Clock().Now()))
		switch ev.Kind {
		case systemd.UnitFailed:
			log.Warn("unit failed", "unit", ev.Unit, "sub_state", ev.SubState, "reported", ok)
		default:
			log.Info("unit recovered", "unit", ev.Unit, "reported", ok)
		}
		return ok
	})
}

// reportRebootStatus sends reboot_required / reboot_not_required events
// when the reboot status changes.
func reportRebootStatus(ctx context.Context, cfg pkgmgr.Config, status pkgmgr.RebootStatusFunc, client *conn.Client, log *slog.Logger) {
	query := func(ctx context.Context) (*pkgmgr.RebootInfo, error) {
		ctx, cancel := context.WithTimeout(ctx, cfg.QueryTimeout())
		defer cancel()
		ri, err := status(ctx)
		if err != nil && ctx.Err() == nil {
			log.Warn("reboot status check failed", "err", err)
		}
		return ri, err
	}
	pkgmgr.WatchReboot(ctx, cfg.RebootCheckInterval(), query, func(_ context.Context, ev pkgmgr.RebootEvent) bool {
		ok := client.SendEvent(rebootEvent(ev))
		log.Info("reboot status changed", "kind", ev.Kind, "reasons", ev.Reasons, "reported", ok)
		return ok
	})
}

// rebootEvent converts a reboot status change into the agent event the
// panel alert evaluator matches.
func rebootEvent(ev pkgmgr.RebootEvent) *agentv1.Event {
	if ev.Kind == pkgmgr.EventRebootNotRequired {
		return &agentv1.Event{Kind: ev.Kind, Message: "no reboot is required", Time: timestamppb.New(ev.Time)}
	}
	msg := "a reboot is required"
	if len(ev.Reasons) > 0 {
		msg += " (" + strings.Join(ev.Reasons, "; ") + ")"
	}
	attrs := map[string]string{"reasons": strings.Join(ev.Reasons, "\n"), "truncated": strconv.FormatBool(ev.Truncated)}
	return &agentv1.Event{Kind: ev.Kind, Message: msg, Attributes: attrs, Time: timestamppb.New(ev.Time)}
}

// unitEvent converts a systemd unit event into the agent event the panel
// alert evaluator matches.
func unitEvent(ev systemd.UnitEvent, now time.Time) *agentv1.Event {
	msg := ev.Unit + " entered the failed state"
	attrs := map[string]string{"unit": ev.Unit}
	if ev.Kind == systemd.UnitRecovered {
		msg = ev.Unit + " is no longer failed"
	} else {
		attrs["sub_state"] = ev.SubState
	}
	if ev.Description != "" {
		msg += " (" + ev.Description + ")"
	}
	return &agentv1.Event{Kind: string(ev.Kind), Message: msg, Attributes: attrs, Time: timestamppb.New(now)}
}

// inventoryLimits converts the inventory section; values outside the valid
// range (only possible in an unvalidated file during enroll) fall back to the
// defaults of the inventory package.
func inventoryLimits(c config.Inventory) inventory.Limits {
	l := inventory.Limits{MaxInterfaces: c.MaxInterfaces, MaxAddressesPerInterface: c.MaxAddressesPerInterface}
	if l.MaxInterfaces > config.MaxInventoryMaxInterfaces {
		l.MaxInterfaces = 0
	}
	if l.MaxAddressesPerInterface > config.MaxInventoryMaxAddressesPerInterface {
		l.MaxAddressesPerInterface = 0
	}
	return l
}

// metricsOptions builds the collector options from the agent configuration;
// unset lists keep the collector defaults.
func metricsOptions(m config.Metrics, log *slog.Logger) metrics.Options {
	opts := metrics.DefaultOptions()
	opts.Logger = log.With("component", "metrics")
	if len(m.FSTypes) > 0 {
		opts.FSTypes = append([]string(nil), m.FSTypes...)
	}
	if len(m.NetExclude) > 0 {
		opts.NetExclude = append([]string(nil), m.NetExclude...)
	}
	if len(m.DiskDevices) > 0 {
		opts.DiskDevices = append([]string(nil), m.DiskDevices...)
	}
	return opts
}
