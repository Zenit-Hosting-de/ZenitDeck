package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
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
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/version"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/web"

	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1/agentv1connect"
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

	handler   http.Handler
	publicTLS *tls.Config

	httpLn  net.Listener
	agentLn net.Listener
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
	a := &App{Deps: d, CA: ca, Signer: signer}
	mlog := d.Log.With("component", "metrics")
	if a.MetricsMode, err = metrics.ApplyRetention(ctx, d.Pool, cfg.Metrics, mlog); err != nil {
		return nil, fmt.Errorf("metrics retention: %w", err)
	}
	mlog.Info("metrics storage", "mode", a.MetricsMode.String(), "retention_raw", cfg.Metrics.RetentionRaw.String())
	a.MetricsHub = metrics.NewHub(cfg.Metrics.SubscriberBuffer)
	a.MetricsIngester = metrics.NewIngester(d.Pool, a.MetricsHub, cfg.Metrics, mlog)
	a.MetricsStore = metrics.NewStore(d.Pool, cfg.Metrics)
	a.Enroll = enroll.NewService(d.Pool, ca, signer, d.Audit, d.Log.With("component", "enroll"), enroll.Options{
		PublicURL:       cfg.PublicURL,
		GatewayEndpoint: cfg.Agent.Endpoint,
		CertValidity:    cfg.Agent.CertValidity.Duration,
		DefaultTTL:      cfg.Enroll.TokenTTL.Duration,
		MaxTTL:          cfg.Enroll.MaxTokenTTL.Duration,
		RateEvery:       cfg.Enroll.RateLimit.Every.Duration,
		RateBurst:       cfg.Enroll.RateLimit.Burst,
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
	})
	if !cfg.HTTP.Insecure {
		if a.publicTLS, err = publicTLSConfig(cfg, ca); err != nil {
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
	interceptors := connect.WithInterceptors(auth.Interceptor(a.Auth, api.Policy(), auth.WithDeniedHook(a.auditDenied),
		auth.WithStreamLimits(auth.StreamLimits{
			RecheckInterval: cfg.Auth.StreamRecheckInterval.Duration,
			MaxDuration:     cfg.Auth.MaxStreamDuration.Duration,
			MaxPerUser:      cfg.Auth.MaxStreamsPerUser,
		})))
	authHandler := api.NewAuthHandler(a.Auth, a.Q, a.Audit, a.Log.With("component", "api"), api.AuthOptions{
		SessionMaxAge:     cfg.Auth.SessionMaxAge.Duration,
		PendingMFATimeout: cfg.Auth.PendingMFATimeout.Duration,
		RateEvery:         cfg.Auth.LoginRateLimit.Every.Duration,
		RateBurst:         cfg.Auth.LoginRateLimit.Burst,
	})
	serverHandler := api.NewServerHandler(a.Pool, a.Enroll, a.Gateway, a.Audit, a.Log.With("component", "api"), api.ServerOptions{
		PingTimeout:    cfg.Agent.ActionTTL.Duration,
		FreshMFAWindow: cfg.Auth.FreshMFAWindow.Duration,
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
	path, h = agentv1connect.NewEnrollmentServiceHandler(a.Enroll)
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

// publicTLSConfig loads the configured certificate or issues one from the internal
// CA for the host of public_url (renewed automatically before it expires).
func publicTLSConfig(cfg config.Config, ca *pki.CA) (*tls.Config, error) {
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.HTTP.TLSCertFile != "" {
		cert, err := tls.LoadX509KeyPair(cfg.HTTP.TLSCertFile, cfg.HTTP.TLSKeyFile)
		if err != nil {
			return nil, fmt.Errorf("load public TLS certificate: %w", err)
		}
		tc.Certificates = []tls.Certificate{cert}
		return tc, nil
	}
	u, err := url.Parse(cfg.PublicURL)
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	var (
		mu   sync.Mutex
		cert *tls.Certificate
	)
	tc.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		mu.Lock()
		defer mu.Unlock()
		if cert == nil || time.Until(cert.Leaf.NotAfter) < 30*24*time.Hour {
			c, err := ca.IssueServerCert([]string{host}, 365*24*time.Hour)
			if err != nil {
				return nil, err
			}
			cert = &c
		}
		return cert, nil
	}
	return tc, nil
}

// Listen binds the public and the agent listener.
func (a *App) Listen() error {
	var err error
	if a.httpLn, err = net.Listen("tcp", a.Cfg.HTTP.Listen); err != nil {
		return fmt.Errorf("listen %s: %w", a.Cfg.HTTP.Listen, err)
	}
	if a.agentLn, err = net.Listen("tcp", a.Cfg.Agent.Listen); err != nil {
		_ = a.httpLn.Close()
		return fmt.Errorf("listen %s: %w", a.Cfg.Agent.Listen, err)
	}
	return nil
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
	grpcSrv := a.Gateway.GRPCServer()

	errCh := make(chan error, 2)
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
		if err := grpcSrv.Serve(a.agentLn); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			errCh <- fmt.Errorf("agent listener: %w", err)
		}
	}()
	a.Log.Info("panel started", "version", version.Version, "commit", version.Commit, "public_url", a.Cfg.PublicURL, "http", a.httpLn.Addr().String(),
		"agent", a.agentLn.Addr().String(), "tls", a.publicTLS != nil, "ca_fingerprint", a.CA.Fingerprint())

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errCh:
	}
	a.Log.Info("shutting down")
	cancel()
	sctx, scancel := context.WithTimeout(context.Background(), a.Cfg.HTTP.ShutdownTimeout.Duration)
	defer scancel()
	grpcSrv.Stop()
	if err := httpSrv.Shutdown(sctx); err != nil {
		a.Log.Warn("http shutdown", "err", err)
		_ = httpSrv.Close()
	}
	return runErr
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
