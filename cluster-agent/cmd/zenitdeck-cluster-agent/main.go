// Command zenitdeck-cluster-agent is the ZenitDeck cluster agent: an
// authenticating reverse proxy from the panel to the Kubernetes API server
// of the cluster it runs in (docs/ARCHITECTURE.md 2.3, 5; docs/cluster-agent.md).
//
// Usage:
//
//	zenitdeck-cluster-agent [run] [--config /etc/zenitdeck-cluster-agent/config.json]
//	zenitdeck-cluster-agent version
package main

import (
	"context"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/clock"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/conn"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/enroll"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/health"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/identity"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/kubeproxy"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/state"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/tunnelauth"
	"github.com/zenit-hosting-de/zenitdeck/cluster-agent/internal/version"
	"github.com/zenit-hosting-de/zenitdeck/proto/security"
	"github.com/zenit-hosting-de/zenitdeck/proto/tunnel"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	cmd := "run"
	if len(args) > 0 && (args[0] == "run" || args[0] == "version") {
		cmd, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("zenitdeck-cluster-agent", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", config.DefaultPath, "configuration file (mounted from the agent Secret)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected arguments: %v\n", fs.Args())
		return 2
	}
	if cmd == "version" {
		fmt.Fprintln(stdout, "zenitdeck-cluster-agent", version.String())
		return 0
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "config: %v\n", err)
		return 1
	}
	log := newLogger(cfg.Log, stderr)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	// After the first signal the agent drains open tunnels for
	// tunnel.shutdown_grace_seconds; a second signal terminates at once.
	defer context.AfterFunc(ctx, func() {
		stop()
		log.Info("shutting down", "tunnel_grace", cfg.ShutdownGrace())
	})()
	if err := runAgent(ctx, cfg, log); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("cluster agent stopped", "err", err)
		return 1
	}
	return 0
}

func newLogger(c config.Log, w io.Writer) *slog.Logger {
	lvl, _ := config.ParseLevel(c.Level)
	opts := &slog.HandlerOptions{Level: lvl}
	if c.Format == "text" {
		return slog.New(slog.NewTextHandler(w, opts))
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}

func runAgent(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	start := time.Now()
	restCfg := &rest.Config{
		Host:            cfg.Kubernetes.APIServerURL,
		TLSClientConfig: rest.TLSClientConfig{CAFile: cfg.Kubernetes.CAFile},
		// client-go re-reads the projected token file periodically.
		BearerTokenFile: cfg.Kubernetes.TokenFile,
		UserAgent:       "zenitdeck-cluster-agent/" + version.Version,
		Timeout:         30 * time.Second,
	}
	kube, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return fmt.Errorf("kubernetes client: %w", err)
	}
	store := state.NewStore(kube, cfg.Secret.Namespace, cfg.Secret.Name)
	material, err := loadOrEnroll(ctx, cfg, store, log)
	if err != nil {
		return err
	}
	if material.Identity.ClusterID != cfg.ClusterID {
		return fmt.Errorf("stored identity belongs to cluster %q, configuration says %q", material.Identity.ClusterID, cfg.ClusterID)
	}

	verifier, err := security.NewVerifier(material.Identity.Proto())
	if err != nil {
		return fmt.Errorf("signing keys: %w", err)
	}
	clk := clock.New(time.Duration(cfg.Clock.MaxCorrectionSeconds)*time.Second, nil)
	auth, err := tunnelauth.New(tunnelauth.Options{
		AgentID: material.Identity.AgentID, ClusterID: cfg.ClusterID, Verifier: verifier, Clock: clk,
		Start: start, Skew: cfg.ClockSkew(), MaxTTL: cfg.HeaderTTL(), NonceMax: cfg.Tunnel.NonceCacheMax,
	})
	if err != nil {
		return err
	}

	caPEM, err := os.ReadFile(cfg.Kubernetes.CAFile)
	if err != nil {
		return fmt.Errorf("in-cluster CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return errors.New("in-cluster CA: no certificate")
	}
	target, err := url.Parse(cfg.Kubernetes.APIServerURL)
	if err != nil {
		return err
	}
	proxy, err := kubeproxy.New(kubeproxy.Options{
		Target: target, RootCAs: roots, ReadOnlyMode: cfg.ReadOnly(), Logger: log,
		Token: &kubeproxy.FileTokenSource{Path: cfg.Kubernetes.TokenFile, Reload: time.Duration(cfg.Kubernetes.TokenReloadSeconds) * time.Second},
	})
	if err != nil {
		return err
	}

	ln := tunnel.NewListener()
	srv := &http.Server{
		Handler:           proxy,
		ConnContext:       conn.ConnContext,
		ReadHeaderTimeout: time.Duration(cfg.Tunnel.RequestHeaderTimeoutSeconds) * time.Second,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelDebug),
	}
	// One request per tunnel: the signed header authorizes exactly one stream.
	srv.SetKeepAlivesEnabled(false)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("tunnel server", "err", err)
		}
	}()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		_ = ln.Close()
	}()

	checker := health.New(kube, 15*time.Second, nil)
	go checker.Run(ctx, time.Duration(cfg.HealthIntervalSeconds)*time.Second)

	client, err := conn.New(conn.Options{
		Config: cfg, Material: material, Store: store, Verifier: verifier, Authorizer: auth, Clock: clk,
		Health: checker, Deliver: ln.Deliver, Version: version.Version, Logger: log,
	})
	if err != nil {
		return err
	}
	log.Info("cluster agent started", "version", version.Version, "commit", version.Commit, "agent_id", material.Identity.AgentID,
		"cluster_id", cfg.ClusterID, "mode", cfg.Mode)
	return client.Run(ctx)
}

// loadOrEnroll returns the identity from the Secret, registering first if
// there is none yet.
func loadOrEnroll(ctx context.Context, cfg config.Config, store *state.Store, log *slog.Logger) (*identity.Material, error) {
	for attempt := 0; ; attempt++ {
		m, err := store.Load(ctx)
		if err == nil {
			return m, nil
		}
		if errors.Is(err, state.ErrNotEnrolled) {
			return enrollAndStore(ctx, cfg, store, log)
		}
		log.Warn("reading agent secret failed", "err", err)
		if err := sleep(ctx, jitter(retryDelay(attempt))); err != nil {
			return nil, err
		}
	}
}

func enrollAndStore(ctx context.Context, cfg config.Config, store *state.Store, log *slog.Logger) (*identity.Material, error) {
	token := cfg.EnrollToken
	// Prefer the Secret's current config.json over the mounted copy, which
	// kubelet refreshes with a delay.
	if raw, err := store.ConfigJSON(ctx); err == nil && raw != nil {
		if cur, err := config.Parse(raw); err == nil {
			token = cur.EnrollToken
		}
	}
	if token == "" {
		return nil, errors.New("not registered and no enroll_token in the configuration: import the cluster again")
	}
	hostname, _ := os.Hostname()
	inv := &agentv1.Inventory{Hostname: hostname, Arch: runtime.GOARCH, OsId: "kubernetes", CpuCount: uint32(runtime.NumCPU())} //nolint:gosec // small
	var m *identity.Material
	for attempt := 0; ; attempt++ {
		var err error
		m, err = enroll.Enroll(ctx, enroll.Options{
			PanelURL: cfg.PanelURL, Token: token, CAFingerprint: cfg.CAFingerprint, ClusterID: cfg.ClusterID, Inventory: inv,
		})
		if err == nil {
			break
		}
		log.Error("registration failed", "err", err, "attempt", attempt+1)
		if err := sleep(ctx, jitter(retryDelay(attempt))); err != nil {
			return nil, err
		}
	}
	log.Info("registered with panel", "agent_id", m.Identity.AgentID)
	// The token is consumed now: keep trying to persist the identity.
	for attempt := 0; ; attempt++ {
		err := store.SaveEnrollment(ctx, m)
		if err == nil {
			return m, nil
		}
		log.Error("storing identity in the agent secret failed", "err", err, "attempt", attempt+1)
		if attempt >= 20 {
			return nil, fmt.Errorf("identity could not be stored (the import token is consumed; import the cluster again): %w", err)
		}
		if err := sleep(ctx, jitter(retryDelay(attempt))); err != nil {
			return nil, err
		}
	}
}

func retryDelay(attempt int) time.Duration {
	d := 2 * time.Second
	for i := 0; i < attempt && d < 5*time.Minute; i++ {
		d *= 2
	}
	return min(d, 5*time.Minute)
}

// jitter spreads d over [d/2, d) so that many agents that failed at the same
// time (panel or API server outage) do not retry in lockstep.
func jitter(d time.Duration) time.Duration {
	return d/2 + time.Duration(rand.Float64()*float64(d/2)) //nolint:gosec // jitter only
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
