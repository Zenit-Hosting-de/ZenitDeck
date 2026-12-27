package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/grpc"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/alerts"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/api"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clusterapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/containersapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/drift"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/enroll"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gameserversapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/importer"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/kubeproxy"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/keystore"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/maintenance"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/metrics"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/rollout"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/rpclog"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/serviceunits"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/streams"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/terminal"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/updates"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/version"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1/agentv1connect"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
	clusteragentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/clusteragent/v1"
)

// caSecretName is the keystore entry of the internal CA.
const caSecretName = "internal-ca-v1"

// apiPrefix is the common path prefix of all Connect services.
const apiPrefix = "/zenitdeck."

// App is a fully wired panel instance.
type App struct {
	*Deps

	CA      *pki.CA
	Signer  *keystore.Signer
	Enroll  *enroll.Service
	Gateway *gateway.Gateway

	// Metrics components: live hub, ingester (fed by the gateway), query store
	// and the storage mode detected at startup.
	MetricsHub      *metrics.Hub
	MetricsIngester *metrics.Ingester
	MetricsStore    *metrics.Store
	MetricsMode     metrics.Mode

	// Telemetry holds the panel's own Prometheus metrics (telemetry.listen).
	Telemetry *telemetry.Metrics

	// Streams pairs data stream requests (log follow, terminal) with the
	// agents' Stream RPCs.
	Streams *streams.Broker
	// ServiceUnits serves ServiceUnitService (systemd units, journal).
	ServiceUnits *serviceunits.Handler

	// Jobs is the persistent job engine (updates, rollouts, drift checks).
	Jobs *jobs.Engine
	// Updates serves UpdateService; UpdateScheduler enqueues the periodic
	// package list refreshes.
	Updates         *updates.Service
	UpdateScheduler *updates.Scheduler

	// Logical clusters: drift checks, rollouts, maintenance windows and the
	// LogicalCluster/Rollout/Maintenance services.
	Drift          *drift.Checker
	DriftScheduler *drift.Scheduler
	Rollouts       *rollout.Manager
	Maintenance    *maintenance.Service
	Clusters       *clusterapi.Service

	// Alerting: agent event hub (fed by the gateway), alert state hub
	// (WatchAlerts), notification sender, evaluator and AlertService.
	AlertEvents    *alerts.EventHub
	AlertHub       *alerts.Hub
	AlertNotifier  *alerts.Notifier
	AlertEvaluator *alerts.Evaluator
	Alerts         *alerts.Service

	// Terminal serves TerminalService, TerminalWS the terminal WebSocket.
	Terminal   *terminal.Service
	TerminalWS *terminal.WSHandler
	// terminalRetention deletes expired terminal recordings
	// (terminal.recording_retention).
	terminalRetention terminal.RetentionOptions

	// Users and SSH keys, firewall and Kubernetes (features_phase2.go).
	phase2Features
	// Containers, API tokens, playbooks, gameservers, backups and cluster
	// type plugins (features_phase3.go).
	phase3Features

	handler   http.Handler
	publicTLS *tls.Config

	// streams is triggered when the public listener shuts down; it ends
	// long-lived API streams (they would otherwise hold the shutdown for the
	// whole http.shutdown_timeout).
	streams *shutdownSignal

	keys *keystore.Store

	httpLn      net.Listener
	agentLn     net.Listener
	telemetryLn net.Listener
}

// New opens the database, applies migrations, loads key material and builds all
// components. Call Close when done.
func New(ctx context.Context, cfg config.Config, log *slog.Logger) (*App, error) {
	d, err := OpenDeps(ctx, cfg, log)
	if err != nil {
		return nil, err
	}
	a, err := newApp(ctx, d)
	if err != nil {
		d.Close()
		return nil, err
	}
	return a, nil
}

func newApp(ctx context.Context, d *Deps) (*App, error) {
	cfg := d.Cfg
	if err := Migrate(ctx, d.Pool, d.Log); err != nil {
		return nil, err
	}
	ks := keystore.New(d.Q, d.Sealer)
	caData, err := ks.GetOrCreate(ctx, caSecretName, pki.Generate)
	if err != nil {
		return nil, fmt.Errorf("internal CA: %w", err)
	}
	ca, err := pki.Load(caData)
	if err != nil {
		return nil, fmt.Errorf("internal CA: %w", err)
	}
	signer, err := keystore.LoadSigner(ctx, ks)
	if err != nil {
		return nil, fmt.Errorf("action signing key: %w", err)
	}
	a := &App{Deps: d, CA: ca, Signer: signer, keys: ks, Telemetry: telemetry.New()}
	a.Telemetry.SetBuildInfo(version.Version, version.Commit)
	a.Telemetry.SetCertificateExpiry(telemetry.CertInternalCA, ca.Certificate().NotAfter)
	d.Audit.CountFailures(a.Telemetry.AuditWriteFailures)
	a.Telemetry.RegisterDBPool(d.Pool.Stat)
	a.Telemetry.RegisterRegisteredCounts(cfg.Jobs.MetricsQueryTimeout.Duration, d.Pool)
	a.streams = newShutdownSignal()
	mlog := d.Log.With("component", "metrics")
	if a.MetricsMode, err = metrics.ApplyRetention(ctx, d.Pool, cfg.Metrics, mlog); err != nil {
		return nil, fmt.Errorf("metrics retention: %w", err)
	}
	mlog.Info("metrics storage", "mode", a.MetricsMode.String(), "retention_raw", cfg.Metrics.RetentionRaw.String())
	a.MetricsHub = metrics.NewHub(cfg.Metrics.SubscriberBuffer)
	a.Telemetry.RegisterWatch(a.MetricsHub)
	a.MetricsIngester = metrics.NewIngester(d.Pool, a.MetricsHub, cfg.Metrics, mlog)
	a.MetricsStore = metrics.NewStore(d.Pool, cfg.Metrics)
	a.Enroll = enroll.NewService(d.Pool, ca, signer, d.Audit, d.Log.With("component", "enroll"), enroll.Options{
		PublicURL:       cfg.PublicURL,
		GatewayEndpoint: cfg.Agent.Endpoint,
		ReleasesDir:     cfg.ReleasesDir,
		CertValidity:    cfg.Agent.CertValidity.Duration,
		DefaultTTL:      cfg.Enroll.TokenTTL.Duration,
		MaxTTL:          cfg.Enroll.MaxTokenTTL.Duration,
		RateEvery:       cfg.Enroll.RateLimit.Every.Duration,
		RateBurst:       cfg.Enroll.RateLimit.Burst,

		RateLimitAuditEvery: cfg.Enroll.RateLimitAuditInterval.Duration,
		RateMaxKeys:         cfg.Enroll.RateLimit.MaxKeys,
		Telemetry:           a.Telemetry,
		// The previous certificates are revoked; close their connection.
		OnReenrolled: func(id uuid.UUID) { a.Gateway.Disconnect(id, "agent enrolled again") },
	})
	// Created before the gateway, which feeds them.
	progress := updates.NewProgressRouter()
	connections := updates.NewConnections()
	a.AlertEvents = alerts.NewEventHub(cfg.Alerts.EventBuffer)
	// Agent events go to the alerts hub and (rollback events) to the
	// firewall manager, which is created in buildFeatures.
	a.agentEvents = &agentEventFanout{hub: a.AlertEvents, dbTimeout: cfg.Agent.DBTimeout.Duration}
	a.Gateway = gateway.New(d.Pool, ca, signer, d.Log.With("component", "gateway"), gateway.Options{
		Hostnames:         cfg.Agent.Hostnames,
		HeartbeatInterval: time.Duration(cfg.Agent.HeartbeatIntervalSeconds) * time.Second,
		MetricsInterval:   time.Duration(cfg.Agent.MetricsIntervalSeconds) * time.Second,
		MissedHeartbeats:  int(cfg.Agent.OfflineAfterMissedHeartbeats),
		CertValidity:      cfg.Agent.CertValidity.Duration,
		ActionTTL:         cfg.Agent.ActionTTL.Duration,
		HelloTimeout:      cfg.Agent.HelloTimeout.Duration,

		Metrics:              a.MetricsIngester,
		MetricsIngestTimeout: cfg.Metrics.IngestTimeout.Duration,
		DBTimeout:            cfg.Agent.DBTimeout.Duration,

		RenewalFraction:    cfg.Agent.RenewalFraction,
		RenewalSlack:       cfg.Agent.RenewalSlack.Duration,
		RenewalMinInterval: cfg.Agent.RenewalMinInterval.Duration,
		EventLogPerMinute:  cfg.Agent.EventLogPerMinute,
		EventsKeep:         cfg.Agent.EventsKeep,

		InventoryMinInterval:   cfg.Agent.InventoryMinInterval.Duration,
		CertRequestMinInterval: cfg.Agent.CertRequestMinInterval.Duration,

		HandshakeTimeout:        cfg.Agent.HandshakeTimeout.Duration,
		MaxConnections:          cfg.Agent.MaxConnections,
		MaxStreamsPerConnection: cfg.Agent.MaxStreamsPerConnection,
		// A cluster agent connection carries its control stream and up to
		// kubernetes.max_tunnels_per_cluster tunnels.
		TransportMaxStreams:   uint32(min(cfg.Kubernetes.MaxTunnelsPerCluster, 100_000)) + 1, //nolint:gosec // G115: validated 1..100000
		MaxMessageBytes:       cfg.Agent.MaxMessageBytes,
		KeepaliveTime:         cfg.Agent.KeepaliveTime.Duration,
		KeepaliveTimeout:      cfg.Agent.KeepaliveTimeout.Duration,
		KeepaliveMinTime:      cfg.Agent.KeepaliveMinTime.Duration,
		MaxSendMessageBytes:   cfg.Agent.MaxSendMessageBytes,
		MaxHeaderListBytes:    cfg.Agent.MaxHeaderListBytes,
		ServerCertValidity:    cfg.Agent.ServerCertValidity.Duration,
		ServerCertRenewBefore: cfg.Agent.ServerCertRenewBefore.Duration,

		Audit:     d.Audit,
		Telemetry: a.Telemetry,

		Progress:    progress,
		Connections: connections,
		Events:      a.agentEvents,
	})
	if err := a.buildFeatures(ctx, progress, connections); err != nil {
		return nil, err
	}
	// Issued now, so that its expiry is exported from the start.
	if err := a.Gateway.PrepareServerCertificate(); err != nil {
		return nil, fmt.Errorf("agent gateway certificate: %w", err)
	}
	if !cfg.HTTP.Insecure {
		if a.publicTLS, err = publicTLSConfig(cfg, ca, d.Log.With("component", "tls"), a.Telemetry); err != nil {
			return nil, err
		}
	}
	a.handler = a.buildHandler()
	return a, nil
}

// buildFeatures creates the components of Phase 1 steps 3-7 (services and
// logs, updates and jobs, logical clusters, alerts, terminal). It runs after
// the gateway exists and before the HTTP handler is built.
func (a *App) buildFeatures(ctx context.Context, progress *updates.ProgressRouter, connections *updates.Connections) error {
	d, cfg := a.Deps, a.Cfg
	var err error

	// Data streams and service units.
	if a.Streams, err = streams.NewBroker(streams.Options{
		Config:   cfg.Streams,
		Send:     a.Gateway.SendToAgent,
		Identify: a.Gateway.IdentifyStream,
		Log:      d.Log.With("component", "streams"),
		Metrics:  a.Telemetry,
	}); err != nil {
		return fmt.Errorf("streams: %w", err)
	}
	a.Telemetry.RegisterStreams(a.Streams.Counts)
	a.Gateway.SetStreamHandler(a.Streams)
	if a.ServiceUnits, err = serviceunits.NewHandler(a.Gateway, serviceunits.BrokerOpener{Broker: a.Streams}, a.Signer,
		d.Audit, d.Log.With("component", "api"), cfg.ServiceUnits); err != nil {
		return fmt.Errorf("service units: %w", err)
	}
	a.ServiceUnits.SetMetrics(a.Telemetry)

	// Job engine and updates. Every job kind is registered before the engine runs.
	if a.Jobs, err = jobs.New(d.Pool, cfg.Jobs, d.Log.With("component", "jobs"), jobs.WithMetrics(a.Telemetry)); err != nil {
		return fmt.Errorf("jobs: %w", err)
	}
	// Reboots issued by the runner suppress server_offline alerts until the
	// agent is back (alert evaluator below).
	plannedReboots := updates.NewPlannedReboots()
	runner, err := updates.NewRunner(updates.RunnerDeps{
		Store: d.Q, Agents: a.Gateway, Jobs: a.Jobs, Audit: d.Audit, Progress: progress, Conns: connections,
		Log: d.Log.With("component", "updates"), Reboots: plannedReboots, Metrics: a.Telemetry,
	}, cfg.Updates)
	if err != nil {
		return fmt.Errorf("updates: %w", err)
	}
	if err := runner.Register(a.Jobs); err != nil {
		return fmt.Errorf("updates: %w", err)
	}
	if a.Updates, err = updates.NewService(d.Pool, d.Q, a.Jobs, a.Gateway, d.Audit, d.Log.With("component", "api"), cfg.Updates,
		updates.ServiceOptions{
			FreshMFAWindow: cfg.Auth.FreshMFAWindow.Duration,
			// The runner of a rollout is stopped with AbortRollout (audited, steps
			// and child jobs aborted); a canceled runner would leave the
			// workflow active.
			NonCancelableKinds: map[string]string{rollout.KindRun: "use AbortRollout to stop a rollout"},
			// UpdateAgents resolves the target agent version here.
			ReleasesDir: cfg.ReleasesDir,
		}); err != nil {
		return fmt.Errorf("updates: %w", err)
	}
	a.UpdateScheduler = updates.NewScheduler(d.Q, a.Jobs, d.Pool, cfg.Updates, d.Log)
	a.Telemetry.RegisterSecurityUpdatesPending(cfg.Jobs.MetricsQueryTimeout.Duration, d.Q.CountServersWithSecurityUpdates)

	// Linux users and SSH keys, firewall (job kinds and drift kinds
	// ssh_keys and firewall).
	driftKinds := drift.DefaultRegistry()
	if err := a.buildAccountsFirewall(connections, driftKinds); err != nil {
		return err
	}

	// Logical clusters: drift checks, rollouts, maintenance windows.
	if a.Drift, err = drift.NewChecker(d.Q, a.Gateway, driftKinds, cfg.Drift, d.Log.With("component", "drift")); err != nil {
		return fmt.Errorf("drift: %w", err)
	}
	a.Drift.SetMetrics(a.Telemetry)
	if err := a.Drift.Register(a.Jobs); err != nil {
		return fmt.Errorf("drift: %w", err)
	}
	if a.DriftScheduler, err = drift.NewScheduler(a.Drift, drift.SchedulerDeps{
		Store: d.Q, Jobs: a.Jobs, DB: d.Pool, Log: d.Log.With("component", "drift"),
	}); err != nil {
		return fmt.Errorf("drift: %w", err)
	}
	if a.Rollouts, err = rollout.New(rollout.Deps{
		Pool:     d.Pool,
		Jobs:     a.Jobs,
		Executor: &rollout.DefaultExecutor{Agents: a.Gateway, Jobs: a.Jobs, Drift: a.Drift, Cfg: cfg.Rollout},
		Health: &rollout.GatewayProber{Agents: a.Gateway, Metrics: d.Q,
			ActionTimeout: cfg.Rollout.ActionTimeout.Duration, MetricsMaxAge: cfg.Rollout.MetricsMaxAge.Duration},
		Audit:   d.Audit,
		Log:     d.Log.With("component", "rollout"),
		Metrics: a.Telemetry,
	}, cfg.Rollout); err != nil {
		return fmt.Errorf("rollout: %w", err)
	}
	a.Telemetry.RegisterRolloutsActive(cfg.Jobs.MetricsQueryTimeout.Duration, a.Rollouts.ActiveCounts)
	if err := a.Rollouts.Register(a.Jobs); err != nil {
		return fmt.Errorf("rollout: %w", err)
	}
	if a.Maintenance, err = maintenance.New(d.Q, d.Audit, cfg.Maintenance, d.Log.With("component", "maintenance")); err != nil {
		return fmt.Errorf("maintenance: %w", err)
	}
	a.Maintenance.SetDB(d.Pool)
	// Kubernetes; provisioning registers the k3s and RKE2 cluster types.
	clusterTypes := clustertypes.DefaultRegistry()
	if err := a.buildKubernetes(clusterTypes); err != nil {
		return err
	}
	// Phase 3 (registers the cluster type plugins in clusterTypes).
	if err := a.buildPhase3(clusterTypes); err != nil {
		return err
	}
	if a.Clusters, err = clusterapi.New(clusterapi.Deps{
		Pool: d.Pool, Jobs: a.Jobs, Drift: a.Drift, Types: clusterTypes, Rollouts: a.Rollouts,
		Maintenance: a.Maintenance, Agents: a.Gateway, Audit: d.Audit, Log: d.Log.With("component", "api"),
	}, cfg.Clusters); err != nil {
		return fmt.Errorf("clusters: %w", err)
	}

	// Alerts. The notifier exists even with alerts disabled: TestChannel
	// sends synchronously through it.
	alog := d.Log.With("component", "alerts")
	a.AlertHub = alerts.NewHub(cfg.Alerts.WatchBuffer)
	rootCAs, err := cfg.Alerts.Notify.RootCAs()
	if err != nil {
		return err
	}
	if a.AlertNotifier, err = alerts.NewNotifier(cfg.Alerts, alerts.NewDBChannels(d.Q, d.Sealer), alog,
		alerts.NotifierOptions{RootCAs: rootCAs, Metrics: a.Telemetry}); err != nil {
		return fmt.Errorf("alerts: %w", err)
	}
	a.Telemetry.RegisterAlertNotifyQueue(a.AlertNotifier.QueueLength)
	// Account lockouts are sent to alerts.security_notifications.channels;
	// delivery needs the running notifier (alerts.enabled).
	if sn := alerts.NewSecurityNotifier(cfg.Alerts, a.AlertNotifier, cfg.PublicURL, alog); sn != nil {
		if cfg.Alerts.Enabled {
			d.Auth.SetLockoutNotifier(sn)
		} else {
			alog.Warn("alerts.security_notifications.channels is set but alerts are disabled: lockout notifications are off")
		}
	}
	if a.AlertEvaluator, err = alerts.NewEvaluator(cfg.Alerts, alerts.EvaluatorDeps{
		Store: d.Q, Maintenance: a.Maintenance, Reboots: plannedReboots, Events: a.alertEventSource(), Notify: a.AlertNotifier, Hub: a.AlertHub,
		Log: alog, PublicURL: cfg.PublicURL, Metrics: a.Telemetry,
	}); err != nil {
		return fmt.Errorf("alerts: %w", err)
	}
	if a.Alerts, err = alerts.NewService(cfg.Alerts, alerts.ServiceDeps{
		Pool: d.Pool, Sealer: d.Sealer, Audit: d.Audit, Hub: a.AlertHub, Tester: a.AlertNotifier,
		PublicURL: cfg.PublicURL, Log: d.Log.With("component", "api"),
	}); err != nil {
		return fmt.Errorf("alerts: %w", err)
	}
	if err := a.buildK8sAlerts(ctx); err != nil {
		return err
	}

	// Terminal. Sessions left open by a previous run (crash, kill) are closed.
	tlog := d.Log.With("component", "terminal")
	tstore := terminal.NewPGStore(d.Pool)
	if n, err := tstore.CloseStale(ctx, time.Now()); err != nil {
		return fmt.Errorf("terminal sessions: %w", err)
	} else if n > 0 {
		tlog.Warn("closed stale terminal sessions", "count", n)
	}
	tickets := terminal.NewTicketStore(cfg.Terminal.TicketTTL.Duration, cfg.Terminal.MaxTickets, cfg.Terminal.MaxTicketsPerUser)
	if a.Terminal, err = terminal.NewService(terminal.ServiceOptions{
		Config: cfg.Terminal, Tickets: tickets, Store: tstore, Sealer: d.Sealer, Servers: terminal.NewPGServerLookup(d.Pool),
		Agents: a.Gateway, Audit: d.Audit, Log: tlog, FreshMFAWindow: cfg.Auth.FreshMFAWindow.Duration,
	}); err != nil {
		return fmt.Errorf("terminal: %w", err)
	}
	if a.TerminalWS, err = terminal.NewWSHandler(terminal.WSOptions{
		Config: cfg.Terminal, PublicURL: cfg.PublicURL, Tickets: tickets, Auth: d.Auth,
		Opener: &terminal.BrokerOpener{Broker: a.Streams, Signer: a.Signer, TTL: cfg.Agent.ActionTTL.Duration},
		Store:  tstore, Sealer: d.Sealer, Audit: d.Audit, Log: tlog,
		RecheckInterval: cfg.Auth.StreamRecheckInterval.Duration,
		Metrics:         a.Telemetry,
	}); err != nil {
		return fmt.Errorf("terminal: %w", err)
	}
	a.Telemetry.RegisterTerminal(a.TerminalWS.Active, tickets.Len)
	a.terminalRetention = terminal.RetentionOptions{Config: cfg.Terminal, Store: tstore, Audit: d.Audit, Log: tlog}

	// Every job kind is registered now: export the queue length per kind.
	a.Telemetry.RegisterJobQueue(a.Jobs.Kinds(), cfg.Jobs.MetricsQueryTimeout.Duration, a.Jobs.QueuedByKind)
	return nil
}

// Handler returns the public HTTP handler (UI, API, enrollment, downloads).
func (a *App) Handler() http.Handler { return a.handler }

// PublicTLSConfig returns the TLS configuration of the public listener (nil when
// http.insecure is set).
func (a *App) PublicTLSConfig() *tls.Config { return a.publicTLS }

func (a *App) buildHandler() http.Handler {
	cfg := a.Cfg
	rlog := a.Log.With("component", "rpc")
	rpcMetrics := rpclog.Metrics(a.Telemetry, rpclog.Procedures(append(api.Services(),
		agentv1.File_zenitdeck_agent_v1_agent_proto.Services().ByName("EnrollmentService"))...))
	// Order (outermost first): RPC metrics, request log, authentication and authorization,
	// user capture for the request log, end of streams on shutdown, and the
	// panic recovery right around the handler.
	interceptors := connect.WithHandlerOptions(
		connect.WithInterceptors(
			rpcMetrics,
			rpclog.Interceptor(rlog),
			// Session cookies and API tokens (Authorization: Bearer zdp_...).
			auth.InterceptorWithAPITokens(a.Auth, a.APITokens, api.Policy(), auth.APITokenOptions{Denied: apiTokenDenied()},
				auth.WithDeniedHook(a.auditDenied),
				auth.WithStreamLimits(auth.StreamLimits{
					RecheckInterval: cfg.Auth.StreamRecheckInterval.Duration,
					MaxDuration:     cfg.Auth.MaxStreamDuration.Duration,
					MaxPerUser:      cfg.Auth.MaxStreamsPerUser,
				})),
			rpclog.CaptureUser(principalName),
			rpclog.CaptureAPIToken(apiTokenID),
			streamShutdown{sig: a.streams},
		),
		rpclog.Recover(rlog),
	)
	authHandler := api.NewAuthHandler(a.Auth, a.Q, a.Audit, a.Log.With("component", "api"), api.AuthOptions{
		SessionMaxAge:     cfg.Auth.SessionMaxAge.Duration,
		PendingMFATimeout: cfg.Auth.PendingMFATimeout.Duration,
		RateEvery:         cfg.Auth.LoginRateLimit.Every.Duration,
		RateBurst:         cfg.Auth.LoginRateLimit.Burst,
		RateMaxKeys:       cfg.Auth.LoginRateLimit.MaxKeys,
	})
	serverHandler := api.NewServerHandler(a.Pool, a.Enroll, a.Gateway, a.Audit, a.Log.With("component", "api"), api.ServerOptions{
		PingTimeout:    cfg.Agent.ActionTTL.Duration,
		FreshMFAWindow: cfg.Auth.FreshMFAWindow.Duration,

		RenewalFraction: cfg.Agent.RenewalFraction,
		RenewalSlack:    cfg.Agent.RenewalSlack.Duration,
		OnDeleted: func(id uuid.UUID) {
			a.MetricsHub.Forget(id)
			a.MetricsIngester.Forget(id)
		},
		Jobs: a.Jobs,
	})
	metricsHandler := metrics.NewHandler(a.MetricsStore, a.MetricsHub, cfg.Metrics, a.Log.With("component", "api"))

	mux := http.NewServeMux()
	// Two request size classes (http.max_body_bytes and, for the services
	// that take bulk documents, http.max_large_body_bytes): the HTTP body
	// limit and the Connect message limits (connectLimits).
	limit := func(h http.Handler) http.Handler { return web.MaxBody(cfg.HTTP.MaxBodyBytes, h) }
	limitLarge := func(h http.Handler) http.Handler { return web.MaxBody(cfg.HTTP.MaxLargeBodyBytes, h) }
	large := connect.WithHandlerOptions(interceptors, connectLimits(cfg.HTTP, true))
	interceptors = connect.WithHandlerOptions(interceptors, connectLimits(cfg.HTTP, false))
	path, h := apiv1connect.NewAuthServiceHandler(authHandler, interceptors)
	mux.Handle(path, limit(h))
	path, h = apiv1connect.NewServerServiceHandler(serverHandler, interceptors)
	mux.Handle(path, limit(h))
	// WatchLatest is a long-lived server stream; the public http.Server sets
	// no read or write timeout (newPublicServer).
	path, h = apiv1connect.NewMetricsServiceHandler(metricsHandler, interceptors)
	mux.Handle(path, limit(h))
	// FollowJournal, WatchJob, WatchRollout and WatchAlerts are long-lived
	// server streams as well.
	path, h = apiv1connect.NewServiceUnitServiceHandler(a.ServiceUnits, interceptors)
	mux.Handle(path, limit(h))
	path, h = apiv1connect.NewUpdateServiceHandler(a.Updates, interceptors)
	mux.Handle(path, limit(h))
	path, h = apiv1connect.NewLogicalClusterServiceHandler(a.Clusters, interceptors)
	mux.Handle(path, limit(h))
	path, h = apiv1connect.NewRolloutServiceHandler(a.Clusters, interceptors)
	mux.Handle(path, limit(h))
	path, h = apiv1connect.NewMaintenanceServiceHandler(a.Clusters, interceptors)
	mux.Handle(path, limit(h))
	path, h = apiv1connect.NewAlertServiceHandler(a.Alerts, interceptors)
	mux.Handle(path, limit(h))
	path, h = apiv1connect.NewTerminalServiceHandler(a.Terminal, interceptors)
	mux.Handle(path, limit(h))
	// The terminal WebSocket authenticates with a single-use ticket bound to
	// the session and client IP (inside ClientIPMiddleware); no body limit.
	mux.Handle("GET "+terminal.WebSocketPath, a.TerminalWS)
	// Users and SSH keys, firewall.
	path, h = apiv1connect.NewAccountServiceHandler(a.AccountsAPI, interceptors)
	mux.Handle(path, limit(h))
	path, h = apiv1connect.NewSSHKeyLibraryServiceHandler(a.SSHKeysAPI, interceptors)
	mux.Handle(path, limit(h))
	path, h = apiv1connect.NewFirewallServiceHandler(a.FirewallAPI, interceptors)
	mux.Handle(path, limit(h))
	// Kubernetes. WatchResources, StreamPodLogs, WatchClusterHealth are
	// long-lived server streams.
	path, h = apiv1connect.NewKubernetesServiceHandler(a.K8sAPI, interceptors)
	mux.Handle(path, limit(h))
	path, h = apiv1connect.NewProvisioningServiceHandler(a.ProvisioningAPI, interceptors)
	mux.Handle(path, limit(h))
	path, h = apiv1connect.NewHelmServiceHandler(a.HelmAPI, large)
	mux.Handle(path, limitLarge(h))
	path, h = apiv1connect.NewK8SResourceServiceHandler(a.K8sResourcesAPI, large)
	mux.Handle(path, limitLarge(h))
	path, h = apiv1connect.NewK8SNodeServiceHandler(a.K8sNodesAPI, interceptors)
	mux.Handle(path, limit(h))
	path, h = apiv1connect.NewK8SMonitoringServiceHandler(a.K8sMonitorAPI, interceptors)
	mux.Handle(path, limit(h))
	// Phase 3: containers and Compose stacks, API tokens, playbooks,
	// gameservers, backups and Velero, cluster type plugins.
	path, h = apiv1connect.NewContainerServiceHandler(a.ContainersAPI, interceptors)
	mux.Handle(path, limit(h))
	path, h = apiv1connect.NewComposeServiceHandler(a.ContainersAPI, large)
	mux.Handle(path, limitLarge(h))
	path, h = apiv1connect.NewAPITokenServiceHandler(a.APITokensAPI, interceptors)
	mux.Handle(path, limit(h))
	path, h = apiv1connect.NewPlaybookServiceHandler(a.PlaybooksAPI, large)
	mux.Handle(path, limitLarge(h))
	path, h = apiv1connect.NewGameserverServiceHandler(a.GameserversAPI, interceptors)
	mux.Handle(path, limit(h))
	path, h = apiv1connect.NewBackupServiceHandler(a.BackupsAPI, interceptors)
	mux.Handle(path, limit(h))
	path, h = apiv1connect.NewVeleroServiceHandler(a.BackupsAPI.Velero(), interceptors)
	mux.Handle(path, limit(h))
	path, h = apiv1connect.NewClusterPluginServiceHandler(a.ClusterPlugins, interceptors)
	mux.Handle(path, limit(h))
	// Container logs/exec and the gameserver console: single-use tickets
	// bound to session and client IP like the terminal; no body limit.
	mux.Handle("GET "+containersapi.LogsPath, a.ContainersWS)
	mux.Handle("GET "+containersapi.ExecPath, a.ContainersWS)
	mux.Handle("GET "+gameserversapi.ConsolePath, a.GameserversWS)
	// Pod exec: same ticket scheme as the terminal WebSocket, no body limit.
	mux.Handle("GET "+a.Cfg.KubernetesResources.Exec.WebSocketPath, a.K8sExecWS)
	// Import YAML of a cluster: authenticated by the single-use token in the
	// path, rate-limited inside.
	mux.Handle("GET "+importer.PathPrefix, limit(a.K8sImport.Handler()))
	// kubectl proxy: authenticated with kubeconfig tokens. No MaxBody: it
	// applies kubernetes.proxy_max_request_bytes itself and needs Hijack for
	// exec, attach and port-forward upgrades.
	mux.Handle(kubeproxy.PathPrefix, a.K8sProxy)
	// Enrollment authenticates with the one-time token itself, not with a
	// session; cluster agent registrations (AGENT_KIND_CLUSTER) go to the
	// Kubernetes importer.
	path, h = agentv1connect.NewEnrollmentServiceHandler(importer.Dispatch(a.Enroll, a.K8sImport),
		connect.WithInterceptors(rpcMetrics, rpclog.Interceptor(rlog)), rpclog.Recover(rlog), connectLimits(cfg.HTTP, false))
	mux.Handle(path, limit(h))

	mux.Handle("GET /install.sh", web.InstallScriptHandler(web.InstallScriptOptions{
		PanelURL: cfg.PublicURL, ReleasesDir: cfg.ReleasesDir, AgentVersion: cfg.AgentVersion,
	}, a.Log.With("component", "install")))
	mux.Handle("/releases/", web.ReleasesHandler("/releases/", cfg.ReleasesDir, a.Log.With("component", "releases")))
	mux.HandleFunc("GET /healthz", a.healthz)
	mux.Handle("/", web.SPAHandler(web.Dist(), apiPrefix))

	hsts := strings.HasPrefix(cfg.PublicURL, "https://")
	return web.ClientIPMiddleware(cfg.HTTP.TrustedProxies,
		web.SecurityHeaders(hsts,
			web.SameOrigin(cfg.PublicURL, mux)))
}

func (a *App) healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := a.Pool.Ping(ctx); err != nil {
		a.Log.Warn("health check failed", "err", err)
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte("ok\n"))
}

// auditDenied records authorization denials of authenticated users.
func (a *App) auditDenied(ctx context.Context, procedure string, p auth.Principal, err error) {
	e := audit.Entry{
		Actor: "anonymous", IP: web.ClientIP(ctx), Action: "authz.denied", Result: audit.ResultDenied,
		Error: connect.CodeOf(err).String(), Details: map[string]any{"procedure": procedure},
	}
	if p.Username != "" {
		e.Actor = p.Username
		e.ActorUserID.UUID, e.ActorUserID.Valid = p.UserID, true
		e.Details["role"] = p.Role.String()
	}
	_ = a.Audit.Write(ctx, e)
}

// Listen binds the public, the agent and (unless disabled) the telemetry listener.
func (a *App) Listen() error {
	var err error
	if a.httpLn, err = net.Listen("tcp", a.Cfg.HTTP.Listen); err != nil {
		return fmt.Errorf("listen %s: %w", a.Cfg.HTTP.Listen, err)
	}
	if a.agentLn, err = net.Listen("tcp", a.Cfg.Agent.Listen); err != nil {
		_ = a.httpLn.Close()
		return fmt.Errorf("listen %s: %w", a.Cfg.Agent.Listen, err)
	}
	if a.Cfg.Telemetry.Listen != "" {
		if a.telemetryLn, err = net.Listen("tcp", a.Cfg.Telemetry.Listen); err != nil {
			_ = a.httpLn.Close()
			_ = a.agentLn.Close()
			return fmt.Errorf("listen %s: %w", a.Cfg.Telemetry.Listen, err)
		}
	}
	return nil
}

// TelemetryAddr returns the bound address of the telemetry listener (after
// Listen), or nil when it is disabled.
func (a *App) TelemetryAddr() net.Addr {
	if a.telemetryLn == nil {
		return nil
	}
	return a.telemetryLn.Addr()
}

// HTTPAddr returns the bound address of the public listener (after Listen).
func (a *App) HTTPAddr() net.Addr { return a.httpLn.Addr() }

// AgentAddr returns the bound address of the agent listener (after Listen).
func (a *App) AgentAddr() net.Addr { return a.agentLn.Addr() }

// Run listens and serves until ctx is canceled.
func (a *App) Run(ctx context.Context) error {
	if err := a.Listen(); err != nil {
		return err
	}
	return a.Serve(ctx)
}

// closeListeners closes any bound listener that has not been handed to a server.
func (a *App) closeListeners() {
	if a.httpLn != nil {
		_ = a.httpLn.Close()
		a.httpLn = nil
	}
	if a.agentLn != nil {
		_ = a.agentLn.Close()
		a.agentLn = nil
	}
	if a.telemetryLn != nil {
		_ = a.telemetryLn.Close()
		a.telemetryLn = nil
	}
}

// onceCloseListener makes Close idempotent so Serve can stop accepting new
// connections before http.Server.Shutdown runs without Shutdown receiving
// net.ErrClosed and forcing Close on active requests.
type onceCloseListener struct {
	net.Listener
	once sync.Once
	err  error
}

func (l *onceCloseListener) Close() error {
	l.once.Do(func() { l.err = l.Listener.Close() })
	return l.err
}

// Serve serves both listeners (bound by Listen) until ctx is canceled or a
// listener fails, then shuts down: open HTTP requests get http.shutdown_timeout to
// finish, agent streams are closed (agents reconnect on their own).
func (a *App) Serve(ctx context.Context) error {
	if a.httpLn == nil || a.agentLn == nil {
		a.closeListeners()
		return errors.New("listeners not bound: call Listen before Serve")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := a.Gateway.Start(ctx); err != nil {
		a.closeListeners()
		return fmt.Errorf("start gateway: %w", err)
	}
	// Background work of the panel and its feature components. The job engine
	// finishes or releases its running jobs on shutdown; all background loops
	// are awaited before returning (the database pool is closed afterwards).
	var bg sync.WaitGroup
	defer bg.Wait()
	bg.Go(func() { a.sessionCleanupLoop(ctx) })
	bg.Go(func() { a.signingKeysLoop(ctx) })
	bg.Go(func() {
		a.Enroll.RunTokenCleanup(ctx, a.Cfg.Enroll.TokenCleanupInterval.Duration, a.Cfg.Enroll.TokenRetention.Duration)
	})
	if a.MetricsMode == metrics.ModePlain {
		bg.Go(func() { metrics.RunCleanup(ctx, a.Pool, a.Cfg.Metrics, a.Log.With("component", "metrics")) })
	}
	// Job engine and feature background loops.
	jobsDone := make(chan struct{})
	bg.Go(func() {
		defer close(jobsDone)
		if err := a.Jobs.Run(ctx); err != nil && ctx.Err() == nil {
			a.Log.Error("job engine stopped", "err", err)
		}
	})
	bg.Go(func() { a.UpdateScheduler.Run(ctx) })
	bg.Go(func() { a.Rollouts.Run(ctx) })
	bg.Go(func() { a.DriftScheduler.Run(ctx) })
	bg.Go(func() { terminal.RunRecordingCleanup(ctx, a.terminalRetention) })
	bg.Go(func() { a.Maintenance.Run(ctx) })
	a.runPhase2(ctx, &bg)
	a.runPhase3(ctx, &bg)
	// Single panel instance: the evaluator is the only writer of alert state.
	if a.Cfg.Alerts.Enabled {
		bg.Go(func() {
			if err := a.AlertNotifier.Run(ctx); err != nil && ctx.Err() == nil {
				a.Log.Error("alert notifier stopped", "err", err)
			}
		})
		bg.Go(func() {
			if err := a.AlertEvaluator.Run(ctx); err != nil && ctx.Err() == nil {
				a.Log.Error("alert evaluator stopped", "err", err)
			}
		})
	}

	httpSrv := newPublicServer(a.Cfg.HTTP, a.handler, a.publicTLS, slog.NewLogLogger(a.Log.Handler(), slog.LevelWarn))
	httpSrv.BaseContext = func(net.Listener) context.Context { return context.WithoutCancel(ctx) }
	// Shutdown does not cancel running handlers: unary requests get the full
	// shutdown_timeout, long-lived streams are ended at once (they end with
	// Unavailable, clients reconnect).
	httpSrv.RegisterOnShutdown(a.streams.trigger)
	grpcSrv := a.Gateway.GRPCServer()
	// Cluster agents share the mTLS agent listener; the tunnel gateway only
	// accepts certificates of kind "cluster" (the node gateway rejects them).
	clusteragentv1.RegisterClusterAgentGatewayServiceServer(grpcSrv, a.K8sGateway)

	var telemetrySrv *http.Server
	errCh := make(chan error, 3)
	if a.telemetryLn != nil {
		telemetrySrv = &http.Server{
			Handler:           a.Telemetry.Handler(),
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      30 * time.Second,
			IdleTimeout:       120 * time.Second,
			ErrorLog:          slog.NewLogLogger(a.Log.Handler(), slog.LevelWarn),
		}
		go func() {
			if err := telemetrySrv.Serve(a.telemetryLn); !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("telemetry listener: %w", err)
			}
		}()
	}
	httpLn := &onceCloseListener{Listener: a.httpLn}
	go func() {
		var err error
		if a.publicTLS != nil {
			err = httpSrv.ServeTLS(httpLn, "", "")
		} else {
			err = httpSrv.Serve(httpLn)
		}
		if !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("public listener: %w", err)
		}
	}()
	go func() {
		if err := grpcSrv.Serve(a.Gateway.Listener(a.agentLn)); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			errCh <- fmt.Errorf("agent listener: %w", err)
		}
	}()
	telemetryAddr := ""
	if a.telemetryLn != nil {
		telemetryAddr = a.telemetryLn.Addr().String()
	}
	a.Log.Info("panel started", "version", version.Version, "commit", version.Commit, "public_url", a.Cfg.PublicURL, "http", a.httpLn.Addr().String(),
		"agent", a.agentLn.Addr().String(), "telemetry", telemetryAddr, "tls", a.publicTLS != nil, "ca_fingerprint", a.CA.Fingerprint())

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errCh:
	}
	a.Log.Info("shutting down")
	cancel()
	// Stop accepting new HTTP/WS connections and end long-lived API streams
	// immediately while running jobs and terminal sessions finish.
	httpSrv.SetKeepAlivesEnabled(false)
	_ = httpLn.Close()
	a.streams.trigger()
	// Hijacked WebSocket connections are not tracked by http.Server: end the
	// terminal sessions (recorded and audited as panel shutdown) while the
	// agent connections still exist, so that their data streams are not torn
	// down first and the sessions do not end as agent errors.
	wsCtx, wsCancel := context.WithTimeout(context.Background(), a.Cfg.HTTP.ShutdownTimeout.Duration)
	var wsWG sync.WaitGroup
	wsWG.Go(func() {
		if err := a.TerminalWS.Shutdown(wsCtx); err != nil {
			a.Log.Warn("terminal shutdown", "err", err)
		}
	})
	wsWG.Go(func() {
		if err := a.K8sExecWS.Shutdown(wsCtx); err != nil {
			a.Log.Warn("kubernetes exec shutdown", "err", err)
		}
	})
	wsWG.Go(func() {
		if err := a.ContainersWS.Shutdown(wsCtx); err != nil {
			a.Log.Warn("containers websocket shutdown", "err", err)
		}
	})
	wsWG.Go(func() {
		if err := a.GameserversWS.Shutdown(wsCtx); err != nil {
			a.Log.Warn("gameservers websocket shutdown", "err", err)
		}
	})
	wsWG.Wait()
	wsCancel()
	// Running jobs (updates, reboots, rollouts) get jobs.shutdown_grace to
	// finish before the engine interrupts them; the agent connections must
	// outlive that, otherwise their pending actions fail at once with
	// "agent disconnected" and the jobs record a failure while the agents
	// keep working.
	drainThenClose(a.Log, jobsDone, a.Cfg.Jobs.ShutdownGrace.Duration+a.Cfg.HTTP.ShutdownTimeout.Duration, func() {
		a.K8sGateway.Shutdown()
		a.Gateway.Shutdown()
	})
	a.agentEvents.stop()
	grpcSrv.Stop()
	// Use a fresh timeout context after drainThenClose so HTTP/telemetry
	// shutdown never receives an already-expired context.
	httpShutdownCtx, httpShutdownCancel := context.WithTimeout(context.Background(), a.Cfg.HTTP.ShutdownTimeout.Duration)
	defer httpShutdownCancel()
	if err := httpSrv.Shutdown(httpShutdownCtx); err != nil {
		a.Log.Warn("http shutdown", "err", err)
		_ = httpSrv.Close()
	}
	// Container and gameserver WebSockets end with their agent streams
	// (closed with the agent connections above).
	a.ContainersWS.Wait()
	a.GameserversWS.Wait()
	if telemetrySrv != nil {
		telCtx, telCancel := context.WithTimeout(context.Background(), a.Cfg.HTTP.ShutdownTimeout.Duration)
		defer telCancel()
		if err := telemetrySrv.Shutdown(telCtx); err != nil {
			a.Log.Warn("telemetry shutdown", "err", err)
			_ = telemetrySrv.Close()
		}
	}
	return runErr
}

// drainThenClose waits until done is closed (the job engine's Run returned)
// or timeout passed, then calls closeFn (the agent gateway shutdown).
func drainThenClose(log *slog.Logger, done <-chan struct{}, timeout time.Duration, closeFn func()) {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		log.Warn("job engine did not stop in time; closing agent connections anyway", "waited", timeout)
	}
	closeFn()
}

// principalName returns the user of an authenticated request for the request log.
func principalName(ctx context.Context) string {
	if p, ok := auth.PrincipalFrom(ctx); ok {
		return p.Username
	}
	return ""
}

// apiTokenID returns the token id of an API token request ("" for
// sessions), for the request log.
func apiTokenID(ctx context.Context) string {
	if t, ok := auth.APITokenFrom(ctx); ok {
		return t.ID.String()
	}
	return ""
}

// streamShutdown ends streaming handlers when done is canceled (shutdown of
// the public listener). The stream ends with Unavailable so that clients
// reconnect; unary calls are not affected.
// shutdownSignal is closed once when the public listener shuts down.
type shutdownSignal struct {
	ch   chan struct{}
	once sync.Once
}

func newShutdownSignal() *shutdownSignal { return &shutdownSignal{ch: make(chan struct{})} }

func (s *shutdownSignal) trigger() { s.once.Do(func() { close(s.ch) }) }

func (s *shutdownSignal) triggered() bool {
	select {
	case <-s.ch:
		return true
	default:
		return false
	}
}

// streamShutdown ends streaming handlers with CodeUnavailable when the panel
// shuts down, so that clients reconnect to the next instance.
type streamShutdown struct{ sig *shutdownSignal }

func (s streamShutdown) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc { return next }

func (s streamShutdown) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (s streamShutdown) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		if s.sig.triggered() {
			return connect.NewError(connect.CodeUnavailable, errPanelShutdown)
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() {
			select {
			case <-s.sig.ch:
				cancel()
			case <-ctx.Done():
			}
		}()
		err := next(ctx, conn)
		if s.sig.triggered() {
			return connect.NewError(connect.CodeUnavailable, errPanelShutdown)
		}
		return err
	}
}

var errPanelShutdown = errors.New("panel shutting down, reconnect")

// ReloadSigningKeys reads the action signing keys from the database and, when
// they changed (keys rotate --stage/--activate), sends the new key set to all
// connected agents.
func (a *App) ReloadSigningKeys(ctx context.Context) error {
	changed, err := a.Signer.Reload(ctx, a.keys)
	if err != nil {
		return fmt.Errorf("reload signing keys: %w", err)
	}
	if !changed {
		return nil
	}
	active, next := a.Signer.KeyIDs()
	n := a.Gateway.PushSigningKeys(ctx)
	nc := a.K8sGateway.PushSigningKeys(ctx)
	a.Log.Warn("action signing keys changed, key set sent to connected agents", "active_key_id", active, "next_key_id", next,
		"agents", n, "cluster_agents", nc)
	return nil
}

// signingKeysLoop reloads the signing keys every agent.signing_keys_reload_interval.
func (a *App) signingKeysLoop(ctx context.Context) {
	t := time.NewTicker(a.Cfg.Agent.SigningKeysReloadInterval.Duration)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := a.ReloadSigningKeys(ctx); err != nil && ctx.Err() == nil {
				a.Log.Error("signing key reload failed", "err", err)
			}
		}
	}
}

// sessionCleanupLoop periodically removes expired sessions.
func (a *App) sessionCleanupLoop(ctx context.Context) {
	t := time.NewTicker(a.Cfg.Auth.SessionCleanupInterval.Duration)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n, err := a.Q.DeleteExpiredSessions(ctx)
			if err != nil {
				if ctx.Err() == nil {
					a.Log.Warn("session cleanup failed", "err", err)
				}
				continue
			}
			if n > 0 {
				a.Log.Debug("expired sessions removed", "count", n)
			}
		}
	}
}
