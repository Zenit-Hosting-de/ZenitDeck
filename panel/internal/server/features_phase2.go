package server

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/accounts"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/accountsapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/alerts"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/drift"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/firewall"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/firewallapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/helmapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/clusters"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/helm"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/importer"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/informers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sjobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8smetrics"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8smonitor"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/kubeproxy"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/nodes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/rbac"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/tunnel"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8sapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8smonitorapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8snodesapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8sresourcesapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/provisioning"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/provisioningapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/terminal"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// phase2Features are the components of Phase 1 steps 8-9 (Linux users and
// SSH keys, firewall) and Phase 2 (Kubernetes). They are embedded in App.
type phase2Features struct {
	// Linux users and SSH keys (accounts.ssh_keys.sync jobs, expiry sweep).
	AccountsAPI     *accountsapi.AccountHandler
	SSHKeysAPI      *accountsapi.LibraryHandler
	AccountsSweeper *accounts.Sweeper

	// Firewall: rollback-protected applies (firewall.apply jobs).
	Firewall    *firewall.Manager
	FirewallAPI *firewallapi.Service

	// Kubernetes foundation: cluster agent tunnel gateway (on the agent
	// listener), import, kubeconfig proxy, RBAC.
	K8sGateway *tunnel.Gateway
	K8sFactory *tunnel.Factory
	K8sImport  *importer.Service
	K8sRBAC    *rbac.Service
	K8sProxy   *kubeproxy.Handler
	K8sAPI     *k8sapi.Service
	k8sJobs    k8sjobs.Deps

	// k3s/RKE2 provisioning and etcd snapshots.
	Provisioning    *provisioning.Manager
	ProvisioningAPI *provisioningapi.Service

	// Resource explorer, Helm, pod exec.
	Helm            *helm.Service
	HelmAPI         *helmapi.Service
	K8sInformers    *informers.Manager
	k8sAccess       *informers.AccessChecker
	K8sResourcesAPI *k8sresourcesapi.Service
	K8sExecWS       *terminal.WSHandler

	// Nodes and monitoring.
	K8sNodesAPI     *k8snodesapi.Service
	K8sMonitor      *k8smonitor.Monitor
	K8sMonitorAPI   *k8smonitorapi.Service
	K8sEvaluator    *alerts.K8sEvaluator
	k8sMetricsHyper bool

	// agentEvents fans agent events out to the alerts hub and the firewall
	// manager (passed to the gateway before the manager exists).
	agentEvents *agentEventFanout
}

// agentEventFanout implements gateway.EventSink: every event goes to the
// alerts event hub; firewall rollback events additionally go to the firewall
// manager (in a goroutine, because Publish must not block and the manager
// writes to the database).
type agentEventFanout struct {
	hub       *alerts.EventHub
	fw        atomic.Pointer[firewall.Manager]
	dbTimeout time.Duration
	// wg tracks running firewall handlers (awaited on shutdown).
	wg sync.WaitGroup
	// stopped is set on shutdown: no new handlers start afterwards.
	stopped atomic.Bool
}

// firewallEventKinds are the agent event kinds the firewall manager handles.
var firewallEventKinds = map[string]bool{"firewall_rollback": true, "firewall_rolled_back": true}

func (f *agentEventFanout) Publish(serverID uuid.UUID, ev *agentv1.Event) bool {
	ok := f.hub.Publish(serverID, ev)
	if m := f.fw.Load(); m != nil && firewallEventKinds[ev.GetKind()] && !f.stopped.Load() {
		f.wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), f.dbTimeout)
			defer cancel()
			m.HandleAgentEvent(ctx, serverID, ev)
		})
	}
	return ok
}

// stop waits for running firewall event handlers.
func (f *agentEventFanout) stop() {
	f.stopped.Store(true)
	f.wg.Wait()
}

// k8sNodeDetector decides whether a server is a Kubernetes node for the
// firewall lockout analysis: a server linked to a Kubernetes cluster
// (k8s_memberships) or one carrying one of firewall.kubernetes_node_labels.
type k8sNodeDetector struct {
	q      *sqlc.Queries
	labels []string
}

func (d k8sNodeDetector) IsKubernetesNode(ctx context.Context, serverID uuid.UUID) (bool, error) {
	if _, err := d.q.GetK8sMembershipByServer(ctx, serverID); err == nil {
		return true, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	labels, err := d.q.ListLabelsForServer(ctx, serverID)
	if err != nil {
		return false, err
	}
	for _, l := range labels {
		for _, k := range d.labels {
			if l.Key == k {
				return true, nil
			}
		}
	}
	return false, nil
}

// bootstrapRenderer renders the cluster agent manifest of a provisioned
// cluster with the import flow: a fresh single-use registration token for
// the existing cluster row, then the same YAML as /import/<token>.yaml. The
// result is only sent in the signed bootstrap action, never stored.
type bootstrapRenderer struct {
	imp *importer.Service
	q   *sqlc.Queries
}

func (r bootstrapRenderer) RenderBootstrapManifest(ctx context.Context, req provisioning.BootstrapRequest) ([]byte, error) {
	var createdBy uuid.UUID
	if req.RequestedBy != "" {
		u, err := r.q.GetUserByUsernameForK8s(ctx, req.RequestedBy)
		switch {
		case err == nil:
			createdBy = u.ID
		case !errors.Is(err, pgx.ErrNoRows):
			return nil, fmt.Errorf("bootstrap manifest: %w", err)
		}
	}
	tok, err := r.imp.CreateToken(ctx, r.q, req.ClusterID, createdBy)
	if err != nil {
		return nil, fmt.Errorf("bootstrap manifest: %w", err)
	}
	return r.imp.Manifest(ctx, tok.Token)
}

// buildAccountsFirewall creates the users/SSH keys and firewall components
// and registers their job kinds (before the engine runs) and drift kinds.
func (a *App) buildAccountsFirewall(connections firewall.ConnectionEvents, reg *drift.Registry) error {
	d, cfg := a.Deps, a.Cfg
	alog := d.Log.With("component", "accounts")
	acctAgent, err := accounts.NewAgent(a.Gateway, accounts.AgentProtocol{})
	if err != nil {
		return fmt.Errorf("accounts: %w", err)
	}
	syncer, err := accounts.NewSyncer(d.Q, acctAgent, cfg.Accounts, alog, nil)
	if err != nil {
		return fmt.Errorf("accounts: %w", err)
	}
	if err := syncer.Register(a.Jobs); err != nil {
		return fmt.Errorf("accounts: %w", err)
	}
	lib, err := accounts.NewLibrary(d.Pool, d.Audit, a.Jobs, syncer, cfg.Accounts, alog)
	if err != nil {
		return fmt.Errorf("accounts: %w", err)
	}
	if a.AccountsSweeper, err = accounts.NewSweeper(d.Pool, d.Audit, a.Jobs, cfg.Accounts, alog); err != nil {
		return fmt.Errorf("accounts: %w", err)
	}
	if err := accounts.RegisterDriftKind(reg, accounts.AgentProtocol{}, syncer.Resolver(), cfg.Accounts); err != nil {
		return fmt.Errorf("accounts: %w", err)
	}
	apiLog := d.Log.With("component", "api")
	if a.AccountsAPI, err = accountsapi.NewAccountHandler(acctAgent, lib, d.Audit, cfg.Accounts, apiLog); err != nil {
		return fmt.Errorf("accounts: %w", err)
	}
	if a.SSHKeysAPI, err = accountsapi.NewLibraryHandler(lib, apiLog); err != nil {
		return fmt.Errorf("accounts: %w", err)
	}

	if a.Firewall, err = firewall.NewManager(cfg.Firewall, firewall.Deps{
		Store:  d.Q,
		Agent:  &firewall.GatewayAgent{GW: a.Gateway, RequestedBy: "system"},
		Jobs:   a.Jobs,
		Conns:  connections,
		Events: a.AlertEvents,
		Nodes:  k8sNodeDetector{q: d.Q, labels: cfg.Firewall.KubernetesNodeLabels},
		Log:    d.Log.With("component", "firewall"),
	}); err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	if err := a.Firewall.Register(a.Jobs); err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	if err := reg.Register(firewall.NewDriftKind(a.Firewall)); err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	a.agentEvents.fw.Store(a.Firewall)
	if a.FirewallAPI, err = firewallapi.NewService(d.Pool, a.Firewall, d.Q, d.Audit, apiLog,
		firewallapi.Options{FreshMFAWindow: cfg.Auth.FreshMFAWindow.Duration}); err != nil {
		return fmt.Errorf("firewall: %w", err)
	}
	return nil
}

// buildKubernetes creates the Kubernetes components that run before the
// logical cluster API: tunnel gateway, import, proxy, RBAC, provisioning
// (registers the k3s/RKE2 cluster types in types), Helm, the resource
// explorer and node management. Job kinds are registered here.
func (a *App) buildKubernetes(types *clustertypes.Registry) error {
	d, cfg := a.Deps, a.Cfg
	kc := cfg.Kubernetes
	apiLog := d.Log.With("component", "api")
	var err error

	// Tunnel gateway (mounted on the agent listener in Serve).
	a.K8sGateway = tunnel.New(d.Q, a.Signer, clusters.NewSink(d.Pool, d.Log.With("component", "k8s.status")),
		&tunnel.CertRenewer{Pool: d.Pool, CA: a.CA, Audit: d.Audit, Validity: cfg.Agent.CertValidity.Duration,
			Fraction: cfg.Agent.RenewalFraction, Slack: cfg.Agent.RenewalSlack.Duration,
			MinInterval: cfg.Agent.RenewalMinInterval.Duration},
		d.Log.With("component", "k8s.gateway"), tunnel.Options{
			HeaderTTL: kc.TunnelHeaderTTL.Duration, OpenTimeout: kc.TunnelOpenTimeout.Duration,
			MaxTunnelsPerCluster: kc.MaxTunnelsPerCluster, HeartbeatInterval: kc.HeartbeatInterval.Duration,
			MissedHeartbeats: kc.MissedHeartbeats, HelloTimeout: kc.HelloTimeout.Duration, DBTimeout: cfg.Agent.DBTimeout.Duration,
			CertRequestMinInterval: cfg.Agent.CertRequestMinInterval.Duration,
		})
	a.Telemetry.Registry().MustRegister(a.K8sGateway.Collectors()...)
	a.K8sFactory = &tunnel.Factory{Dialer: a.K8sGateway}

	a.K8sImport = importer.New(d.Pool, a.CA, a.Signer, d.Audit, d.Log.With("component", "k8s.import"), importer.Options{
		PublicURL: cfg.PublicURL, GatewayEndpoint: cfg.Agent.Endpoint, CertValidity: cfg.Agent.CertValidity.Duration, Config: kc,
		// The previous agents of the cluster are retired: end their connection.
		OnRegistered: func(clusterID, _ uuid.UUID) { a.K8sGateway.Disconnect(clusterID) },
	})
	k8sClusters := clusters.NewService(d.Pool, clusters.FactoryNodes{Factory: a.K8sFactory})
	a.K8sRBAC = rbac.NewService(d.Pool, rbac.FactoryClients{Factory: a.K8sFactory}, d.Audit, d.Log.With("component", "k8s.rbac"))
	a.K8sProxy = kubeproxy.New(kubeproxy.DBStore{Pool: d.Pool}, a.K8sGateway, d.Audit, d.Log.With("component", "k8s.proxy"), kc)
	if a.K8sAPI, err = k8sapi.New(k8sapi.Deps{
		Pool: d.Pool, Audit: d.Audit, Log: apiLog, Importer: a.K8sImport, Clusters: k8sClusters, RBAC: a.K8sRBAC,
		Agents: a.K8sGateway, PublicURL: cfg.PublicURL, Config: kc, FreshMFAWindow: cfg.Auth.FreshMFAWindow.Duration,
		// The informers of a deleted cluster (created below) are stopped:
		// their caches and reflectors would otherwise live until restart.
		OnDeleted: func(id uuid.UUID) {
			if a.K8sInformers != nil {
				a.K8sInformers.StopCluster(id)
			}
			if a.K8sMonitor != nil {
				a.K8sMonitor.ForgetCluster(id)
			}
		},
		OnRBACChanged: func(id uuid.UUID) {
			if a.k8sAccess != nil {
				a.k8sAccess.ForgetCluster(id)
			}
		},
	}); err != nil {
		return fmt.Errorf("kubernetes: %w", err)
	}
	a.k8sJobs = k8sjobs.Deps{Pool: d.Pool, Engine: a.Jobs, RBAC: a.K8sRBAC, Connected: a.K8sGateway.IsConnected,
		Config: kc, Log: d.Log.With("component", "k8s.jobs")}
	if err := k8sjobs.Register(a.k8sJobs); err != nil {
		return fmt.Errorf("kubernetes: %w", err)
	}

	// Nodes: service, drain jobs and the step executor of the provisioning
	// workflows (drain, uncordon, delete node as the confirming user).
	nodeClients := nodes.TunnelClients{Factory: a.K8sFactory}
	metricsGetter := k8smetrics.TunnelGetter{Factory: a.K8sFactory}
	nodeSvc, err := nodes.NewService(cfg.KubernetesNodes, nodes.Deps{
		Store: d.Q, Clients: nodeClients, Metrics: metricsGetter, ClusterConnected: a.K8sGateway.IsConnected,
		ServerConnected: a.Gateway.IsConnected, Log: d.Log.With("component", "k8s.nodes"),
	})
	if err != nil {
		return fmt.Errorf("kubernetes nodes: %w", err)
	}
	drainer := nodes.NewDrainer(cfg.KubernetesNodes)
	users := nodes.DBUsers{Q: d.Q}
	drains := &nodes.DrainJobs{Svc: nodeSvc, Drainer: drainer, Users: users, Audit: d.Audit, Engine: a.Jobs}
	if err := drains.Register(); err != nil {
		return fmt.Errorf("kubernetes nodes: %w", err)
	}
	stepExec, err := nodes.NewStepExecutor(nodeSvc, drainer, users)
	if err != nil {
		return fmt.Errorf("kubernetes nodes: %w", err)
	}
	if a.K8sNodesAPI, err = k8snodesapi.New(k8snodesapi.Deps{Nodes: nodeSvc, Drains: drains, Tx: k8snodesapi.PoolTx{Pool: d.Pool},
		Audit: d.Audit, Log: apiLog}); err != nil {
		return fmt.Errorf("kubernetes nodes: %w", err)
	}

	// Provisioning (k3s/RKE2) with the import YAML as bootstrap manifest.
	agent := provisioning.NewGatewayAgent(a.Gateway)
	if a.Provisioning, err = provisioning.New(cfg.Provisioning, provisioning.Deps{
		Pool: d.Pool, Jobs: a.Jobs, Agent: agent, Encoder: agent, Sealer: d.Sealer,
		Renderer: bootstrapRenderer{imp: a.K8sImport, q: d.Q},
		Nodes:    stepExec, K8sSteps: stepExec, DrainTimeout: cfg.KubernetesNodes.Workflow.DrainTimeout.Duration,
		Log: d.Log,
	}); err != nil {
		return fmt.Errorf("provisioning: %w", err)
	}
	if err := a.Provisioning.Register(a.Jobs); err != nil {
		return fmt.Errorf("provisioning: %w", err)
	}
	if err := a.Provisioning.RegisterTypes(types); err != nil {
		return fmt.Errorf("provisioning: %w", err)
	}
	if a.ProvisioningAPI, err = provisioningapi.NewService(d.Pool, a.Provisioning, d.Audit, apiLog,
		provisioningapi.Options{FreshMFAWindow: cfg.Auth.FreshMFAWindow.Duration}); err != nil {
		return fmt.Errorf("provisioning: %w", err)
	}

	// Helm.
	if a.Helm, err = helm.New(helm.Deps{DB: d.Pool, Sealer: d.Sealer, Configs: helm.TunnelConfigs{Factory: a.K8sFactory},
		Audit: d.Audit, Config: cfg.Helm, Log: d.Log.With("component", "helm")}); err != nil {
		return fmt.Errorf("helm: %w", err)
	}
	if err := a.Helm.RegisterJobs(a.Jobs); err != nil {
		return fmt.Errorf("helm: %w", err)
	}
	if a.HelmAPI, err = helmapi.New(helmapi.Deps{Pool: d.Pool, Audit: d.Audit, Helm: a.Helm, Jobs: a.Jobs,
		FreshMFAWindow: cfg.Auth.FreshMFAWindow.Duration, Log: apiLog}); err != nil {
		return fmt.Errorf("helm: %w", err)
	}

	// Resource explorer and pod exec (own ticket store and WebSocket).
	clients := informers.TunnelClients{Factory: a.K8sFactory}
	if a.K8sInformers, err = informers.NewManager(cfg.KubernetesInformers, clients, d.Log.With("component", "k8s.informers")); err != nil {
		return fmt.Errorf("kubernetes informers: %w", err)
	}
	disc := informers.NewDiscovery(cfg.KubernetesInformers, clients)
	access := informers.NewAccessChecker(cfg.KubernetesInformers, clients)
	a.k8sAccess = access
	a.K8sInformers.SetDiscovery(disc)
	a.K8sInformers.SetAccessChecker(access)
	rc := cfg.KubernetesResources
	execTickets := terminal.NewTicketStore(cfg.Terminal.TicketTTL.Duration, cfg.Terminal.MaxTickets, cfg.Terminal.MaxTicketsPerUser)
	execTargets := k8sresourcesapi.NewExecTargets(rc.Exec.TargetTTL.Duration, rc.Exec.MaxPendingTargets)
	if a.K8sResourcesAPI, err = k8sresourcesapi.New(k8sresourcesapi.Deps{
		Config: rc, Clients: clients, Watcher: a.K8sInformers,
		Discovery: disc,
		Access:    access,
		Clusters:  k8sresourcesapi.PGClusters{Pool: d.Pool}, Agents: a.K8sGateway, Audit: d.Audit, Log: apiLog,
		PrincipalRevalidator: k8sresourcesapi.PGPrincipalRevalidator{Pool: d.Pool},
		FreshMFAWindow:       cfg.Auth.FreshMFAWindow.Duration, ExecTickets: execTickets, ExecTargets: execTargets,
	}); err != nil {
		return fmt.Errorf("kubernetes resources: %w", err)
	}
	// The exec WebSocket reuses the terminal infrastructure (tickets bound to
	// session and client IP, recording, audit) with the exec settings.
	execCfg := cfg.Terminal
	execCfg.Enabled = rc.Exec.Enabled
	execCfg.MinRole = rc.Exec.MinRole
	if a.K8sExecWS, err = terminal.NewWSHandler(terminal.WSOptions{
		Config: execCfg, PublicURL: cfg.PublicURL, Tickets: execTickets, Auth: d.Auth,
		Opener: &k8sresourcesapi.ExecOpener{Targets: execTargets, Clients: clients, Log: d.Log.With("component", "k8s.exec")},
		Store:  terminal.NewPGStore(d.Pool), Sealer: d.Sealer, Audit: d.Audit, Log: d.Log.With("component", "k8s.exec"),
		RecheckInterval: cfg.Auth.StreamRecheckInterval.Duration,
	}); err != nil {
		return fmt.Errorf("kubernetes exec: %w", err)
	}

	// Monitoring (alerts are wired in buildK8sAlerts once the notifier exists).
	if a.K8sMonitor, err = k8smonitor.New(cfg.K8sMonitoring, k8smonitor.Deps{
		Store:     d.Q,
		Collector: &k8smonitor.Collector{Cfg: cfg.K8sMonitoring, Clients: nodeClients, Metrics: metricsGetter},
		Connected: a.K8sGateway.IsConnected, Log: d.Log.With("component", "k8s.monitor"),
	}); err != nil {
		return fmt.Errorf("kubernetes monitoring: %w", err)
	}
	if a.K8sMonitorAPI, err = k8smonitorapi.New(k8smonitorapi.Deps{Monitor: a.K8sMonitor, Clusters: d.Q, Log: apiLog}); err != nil {
		return fmt.Errorf("kubernetes monitoring: %w", err)
	}
	return nil
}

// buildK8sAlerts applies the k8s_metrics retention and creates the
// Kubernetes alert evaluator (after the alert notifier).
func (a *App) buildK8sAlerts(ctx context.Context) error {
	d, cfg := a.Deps, a.Cfg
	var err error
	if a.k8sMetricsHyper, err = k8smonitor.ApplyRetention(ctx, d.Pool, cfg.K8sMonitoring, d.Log.With("component", "k8s.monitor")); err != nil {
		return fmt.Errorf("kubernetes metrics retention: %w", err)
	}
	if a.K8sEvaluator, err = alerts.NewK8sEvaluator(cfg.Alerts.KubernetesRules, alerts.K8sEvaluatorDeps{
		Store: d.Q, Source: a.K8sMonitor, Notify: a.AlertNotifier, Log: d.Log.With("component", "alerts.k8s"),
		PublicURL: cfg.PublicURL, Location: cfg.Alerts.Location(),
	}); err != nil {
		return fmt.Errorf("kubernetes alerts: %w", err)
	}
	return nil
}

// runPhase2 starts the background work of the components above; it returns
// when ctx ends (bg is awaited by Serve).
func (a *App) runPhase2(ctx context.Context, bg *sync.WaitGroup) {
	log := a.Log
	// Single panel instance: no cluster agent is connected yet.
	if err := a.Q.SetAllK8sClustersOffline(ctx); err != nil {
		log.Warn("mark kubernetes clusters offline", "err", err)
	}
	if a.Firewall != nil {
		if n, err := a.Firewall.RecoverOrphanedApplies(ctx); err != nil {
			log.Warn("recover orphaned firewall applies", "err", err)
		} else if n > 0 {
			log.Warn("recovered orphaned firewall applies", "count", n)
		}
	}
	bg.Go(func() {
		if err := a.AccountsSweeper.Run(ctx); err != nil && ctx.Err() == nil {
			log.Error("ssh key expiry sweeper stopped", "err", err)
		}
	})
	bg.Go(func() { a.K8sGateway.Run(ctx) })
	bg.Go(func() { k8sjobs.Run(ctx, a.k8sJobs) })
	bg.Go(func() { a.Provisioning.Sweeper().Run(ctx) })
	bg.Go(func() { a.Helm.Run(ctx, a.Jobs) })
	bg.Go(func() {
		a.K8sInformers.Run(ctx)
		a.K8sInformers.Shutdown()
	})
	bg.Go(func() { a.K8sMonitor.Run(ctx) })
	if !a.k8sMetricsHyper {
		bg.Go(func() { k8smonitor.RunCleanup(ctx, a.Pool, a.Cfg.K8sMonitoring, log.With("component", "k8s.monitor")) })
	}
	// Single panel instance, like the server evaluator.
	if a.Cfg.Alerts.Enabled && a.Cfg.Alerts.KubernetesRules.Enabled {
		bg.Go(func() { a.K8sEvaluator.Run(ctx) })
	}
}
