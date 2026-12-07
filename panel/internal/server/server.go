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

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/api"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/enroll"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gateway"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/keystore"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/metrics"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/pki"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/rpclog"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/telemetry"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/version"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1/agentv1connect"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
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
		MaxMessageBytes:         cfg.Agent.MaxMessageBytes,
		KeepaliveTime:           cfg.Agent.KeepaliveTime.Duration,
		KeepaliveTimeout:        cfg.Agent.KeepaliveTimeout.Duration,
		ServerCertValidity:      cfg.Agent.ServerCertValidity.Duration,
		ServerCertRenewBefore:   cfg.Agent.ServerCertRenewBefore.Duration,

		Audit:     d.Audit,
		Telemetry: a.Telemetry,
	})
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

// Handler returns the public HTTP handler (UI, API, enrollment, downloads).
func (a *App) Handler() http.Handler { return a.handler }

// PublicTLSConfig returns the TLS configuration of the public listener (nil when
// http.insecure is set).
func (a *App) PublicTLSConfig() *tls.Config { return a.publicTLS }

func (a *App) buildHandler() http.Handler {
	cfg := a.Cfg
	rlog := a.Log.With("component", "rpc")
	rpcMetrics := rpclog.Metrics(a.Telemetry, rpclog.Procedures(
		apiv1.File_zenitdeck_api_v1_auth_proto.Services().ByName("AuthService"),
		apiv1.File_zenitdeck_api_v1_server_proto.Services().ByName("ServerService"),
		apiv1.File_zenitdeck_api_v1_metrics_proto.Services().ByName("MetricsService"),
		agentv1.File_zenitdeck_agent_v1_agent_proto.Services().ByName("EnrollmentService"),
	))
	// Order (outermost first): RPC metrics, request log, authentication and authorization,
	// user capture for the request log, end of streams on shutdown, and the
	// panic recovery right around the handler.
	interceptors := connect.WithHandlerOptions(
		connect.WithInterceptors(
			rpcMetrics,
			rpclog.Interceptor(rlog),
			auth.Interceptor(a.Auth, api.Policy(), auth.WithDeniedHook(a.auditDenied),
				auth.WithStreamLimits(auth.StreamLimits{
					RecheckInterval: cfg.Auth.StreamRecheckInterval.Duration,
					MaxDuration:     cfg.Auth.MaxStreamDuration.Duration,
					MaxPerUser:      cfg.Auth.MaxStreamsPerUser,
				})),
			rpclog.CaptureUser(principalName),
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
	})
	metricsHandler := metrics.NewHandler(a.MetricsStore, a.MetricsHub, cfg.Metrics, a.Log.With("component", "api"))

	mux := http.NewServeMux()
	limit := func(h http.Handler) http.Handler { return web.MaxBody(cfg.HTTP.MaxBodyBytes, h) }
	path, h := apiv1connect.NewAuthServiceHandler(authHandler, interceptors)
	mux.Handle(path, limit(h))
	path, h = apiv1connect.NewServerServiceHandler(serverHandler, interceptors)
	mux.Handle(path, limit(h))
	// WatchLatest is a long-lived server stream; http.Server sets no WriteTimeout.
	path, h = apiv1connect.NewMetricsServiceHandler(metricsHandler, interceptors)
	mux.Handle(path, limit(h))
	// Enrollment authenticates with the one-time token itself, not with a session.
	path, h = agentv1connect.NewEnrollmentServiceHandler(a.Enroll,
		connect.WithInterceptors(rpcMetrics, rpclog.Interceptor(rlog)), rpclog.Recover(rlog))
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

// Serve serves both listeners (bound by Listen) until ctx is canceled or a
// listener fails, then shuts down: open HTTP requests get http.shutdown_timeout to
// finish, agent streams are closed (agents reconnect on their own).
func (a *App) Serve(ctx context.Context) error {
	if a.httpLn == nil || a.agentLn == nil {
		return errors.New("listeners not bound: call Listen before Serve")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := a.Gateway.Start(ctx); err != nil {
		return fmt.Errorf("start gateway: %w", err)
	}
	go a.sessionCleanupLoop(ctx)
	go a.signingKeysLoop(ctx)
	go a.Enroll.RunTokenCleanup(ctx, a.Cfg.Enroll.TokenCleanupInterval.Duration, a.Cfg.Enroll.TokenRetention.Duration)
	if a.MetricsMode == metrics.ModePlain {
		go metrics.RunCleanup(ctx, a.Pool, a.Cfg.Metrics, a.Log.With("component", "metrics"))
	}

	httpSrv := &http.Server{
		Handler:           a.handler,
		TLSConfig:         a.publicTLS,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(a.Log.Handler(), slog.LevelWarn),
		BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}
	// Shutdown does not cancel running handlers: unary requests get the full
	// shutdown_timeout, long-lived streams are ended at once (they end with
	// Unavailable, clients reconnect).
	httpSrv.RegisterOnShutdown(a.streams.trigger)
	grpcSrv := a.Gateway.GRPCServer()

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
	go func() {
		var err error
		if a.publicTLS != nil {
			err = httpSrv.ServeTLS(a.httpLn, "", "")
		} else {
			err = httpSrv.Serve(a.httpLn)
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
	sctx, scancel := context.WithTimeout(context.Background(), a.Cfg.HTTP.ShutdownTimeout.Duration)
	defer scancel()
	a.Gateway.Shutdown()
	grpcSrv.Stop()
	if err := httpSrv.Shutdown(sctx); err != nil {
		a.Log.Warn("http shutdown", "err", err)
		_ = httpSrv.Close()
	}
	if telemetrySrv != nil {
		if err := telemetrySrv.Shutdown(sctx); err != nil {
			a.Log.Warn("telemetry shutdown", "err", err)
			_ = telemetrySrv.Close()
		}
	}
	return runErr
}

// principalName returns the user of an authenticated request for the request log.
func principalName(ctx context.Context) string {
	if p, ok := auth.PrincipalFrom(ctx); ok {
		return p.Username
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
	a.Log.Warn("action signing keys changed, key set sent to connected agents", "active_key_id", active, "next_key_id", next, "agents", n)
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
