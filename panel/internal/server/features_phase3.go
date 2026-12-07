package server

import (
	"context"
	"fmt"
	"maps"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/alerts"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/apitokens"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/apitokensapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/backups"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/backupsapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clusterpluginsapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/clustertools"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/clustertypes/plugins"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/containers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/containersapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gameservers"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gameserversapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/velero"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/playbooks"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/playbooksapi"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/rollout"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// phase3Features are the components of Phase 3: Docker/Podman containers
// and Compose stacks, API tokens, playbooks, gameservers, backups (with
// Velero) and the cluster type plugins. They are embedded in App.
type phase3Features struct {
	// Containers: agent operations, the Compose stack library and its jobs,
	// the API and the logs/exec WebSocket.
	Containers     *containers.Service
	ComposeLibrary *containers.Library
	ContainersAPI  *containersapi.Service
	ContainersWS   *containersapi.WSHandler

	// API tokens (CLI, automation).
	APITokens    *apitokens.Service
	APITokensAPI *apitokensapi.Handler

	// Playbooks (runs execute as rollouts with the action type "playbook").
	Playbooks    *playbooks.Service
	PlaybooksAPI *playbooksapi.Service

	// Gameservers and their console WebSocket.
	Gameservers    *gameservers.Service
	GameserversAPI *gameserversapi.Service
	GameserversWS  *gameserversapi.WSHandler

	// Backups and the Velero view of Kubernetes clusters.
	Backups    *backups.Service
	Velero     *velero.Service
	BackupsAPI *backupsapi.Service

	// Cluster type plugins (Proxmox VE, Ceph, HA keepalived/Patroni/Redis).
	ClusterPlugins *clusterpluginsapi.Service

	// Alert event sources between the agent event hub and the evaluator:
	// container restart loops, then failed backups and restore tests.
	RestartLoops *alerts.RestartLoopSource
	BackupEvents *alerts.BackupEventSource
}

// alertEventSource is the event source of the alert evaluator.
func (p *phase3Features) alertEventSource() alerts.EventSource { return p.BackupEvents }

// apiTokenDenied returns the procedures API tokens may not call: the
// browser-only authentication procedures and every procedure that issues a
// WebSocket ticket bound to the browser session (terminal, pod exec,
// container logs/exec, gameserver console).
func apiTokenDenied() map[string]bool {
	m := auth.DefaultAPITokenDenied()
	maps.Copy(m, map[string]bool{
		apiv1connect.TerminalServiceCreateTerminalTicketProcedure:         true,
		apiv1connect.K8SResourceServiceCreateExecTicketProcedure:          true,
		apiv1connect.ContainerServiceCreateContainerStreamTicketProcedure: true,
		apiv1connect.GameserverServiceCreateConsoleTicketProcedure:        true,
	})
	return m
}

// playbookRollouts adapts *rollout.Manager to playbooks.Rollouts (rollout
// does not import playbooks).
type playbookRollouts struct{ m *rollout.Manager }

func (r playbookRollouts) StartPlaybook(ctx context.Context, a playbooks.Actor, req playbooks.RolloutRequest) (uuid.UUID, error) {
	ro, err := r.m.Start(ctx, a, rollout.StartRequest{
		Name:               req.Name,
		Target:             rollout.Target{ServerIDs: req.ServerIDs},
		Action:             rollout.Action{Type: rollout.ActionPlaybook, Playbook: &rollout.PlaybookRef{RunID: req.RunID}},
		Strategy:           req.Strategy,
		IncludeMaintenance: req.IncludeMaintenance,
	})
	if err != nil {
		return uuid.Nil, err
	}
	return ro.ID, nil
}

func (r playbookRollouts) Get(ctx context.Context, id uuid.UUID) (rollout.Rollout, error) {
	return r.m.Get(ctx, id)
}

// buildPhase3 creates the Phase 3 components and registers their job kinds
// (before the engine runs) and the cluster type plugins (in types, before the
// logical cluster API is built). It runs after the rollout manager, the
// firewall manager and the Kubernetes tunnel exist.
func (a *App) buildPhase3(types *clustertypes.Registry) error {
	d, cfg := a.Deps, a.Cfg
	apiLog := d.Log.With("component", "api")
	var err error

	// Alert event sources: agent event hub -> restart loops -> backup events.
	a.RestartLoops = alerts.NewRestartLoopSource(a.AlertEvents, cfg.Alerts.ContainerRestartLoop, cfg.Alerts.EventBuffer)
	a.BackupEvents = alerts.NewBackupEventSource(a.RestartLoops, cfg.Alerts.EventBuffer)

	// Containers and Compose stacks.
	if a.Containers, err = containers.NewService(&containers.GatewayAgent{GW: a.Gateway, Codec: containers.ProtoCodec{}, RequestedBy: "system"},
		cfg.Containers); err != nil {
		return fmt.Errorf("containers: %w", err)
	}
	if a.ComposeLibrary, err = containers.NewLibrary(d.Pool, d.Sealer, a.Jobs, cfg.Containers); err != nil {
		return fmt.Errorf("containers: %w", err)
	}
	composeRunner := containers.NewRunner(a.ComposeLibrary, a.Containers, containers.PGServerLister{DB: d.Pool},
		d.Log.With("component", "containers"))
	if err := composeRunner.RegisterJobs(a.Jobs); err != nil {
		return fmt.Errorf("containers: %w", err)
	}
	sc := cfg.Containers.Streams
	ctrTickets := containersapi.NewTicketStore(sc.TicketTTL.Duration, sc.MaxTickets, sc.MaxTicketsPerUser)
	if a.ContainersAPI, err = containersapi.New(containersapi.Options{
		Service: a.Containers, Library: a.ComposeLibrary, Runner: composeRunner, Jobs: a.Jobs, JobsDB: d.Pool,
		Tickets: ctrTickets, Servers: d.Q, Audit: d.Audit, FreshMFAWindow: cfg.Auth.FreshMFAWindow.Duration, Log: apiLog,
	}); err != nil {
		return fmt.Errorf("containers: %w", err)
	}
	if a.ContainersWS, err = containersapi.NewWSHandler(containersapi.WSOptions{
		Config: cfg.Containers, PublicURL: cfg.PublicURL, Tickets: ctrTickets, Auth: d.Auth,
		Opener: &containersapi.BrokerStreamOpener{Broker: a.Streams, Signer: a.Signer, Authorize: containersapi.ProtoStreamAuthorizer,
			TTL: cfg.Agent.ActionTTL.Duration},
		Audit: d.Audit, Log: d.Log.With("component", "containers.ws"), RecheckInterval: cfg.Auth.StreamRecheckInterval.Duration,
	}); err != nil {
		return fmt.Errorf("containers: %w", err)
	}

	// API tokens (the auth interceptor in buildHandler authenticates them).
	if a.APITokens, err = apitokens.New(d.Q, cfg.APITokens, d.Log.With("component", "apitokens")); err != nil {
		return fmt.Errorf("api tokens: %w", err)
	}
	a.Telemetry.Registry().MustRegister(a.APITokens.Collectors()...)
	if a.APITokensAPI, err = apitokensapi.New(apitokensapi.Deps{Tokens: a.APITokens, Audit: d.Audit,
		Log: d.Log.With("component", "apitokensapi"), FreshMFAWindow: cfg.Auth.FreshMFAWindow.Duration}); err != nil {
		return fmt.Errorf("api tokens: %w", err)
	}

	// Playbooks: runs are rollouts whose steps run the job kind
	// playbook.server.
	if a.Playbooks, err = playbooks.New(playbooks.Deps{Pool: d.Pool, Rollouts: playbookRollouts{m: a.Rollouts},
		Firewall: a.Firewall, Audit: d.Audit, Log: d.Log.With("component", "playbooks")}, cfg.Playbooks); err != nil {
		return fmt.Errorf("playbooks: %w", err)
	}
	pbExec := &playbooks.Executor{
		Store: d.Q, Agents: a.Gateway,
		Firewall: &playbooks.FirewallManagerApplier{Firewall: a.Firewall, Jobs: a.Jobs, Audit: d.Audit,
			InTx:                 func(ctx context.Context, fn func(pgx.Tx) error) error { return pgx.BeginFunc(ctx, d.Pool, fn) },
			DefaultRollbackAfter: cfg.Playbooks.FirewallRollbackAfter.Duration},
		Limits: cfg.Playbooks.Limits(), ActionTimeout: cfg.Playbooks.ActionTimeout.Duration,
		MaxResultBytes: cfg.Playbooks.MaxResultBytes, Log: d.Log.With("component", "playbooks"),
	}
	if err := pbExec.Register(a.Jobs); err != nil {
		return fmt.Errorf("playbooks: %w", err)
	}
	if a.PlaybooksAPI, err = playbooksapi.NewService(a.Playbooks, cfg.Auth.FreshMFAWindow.Duration, apiLog); err != nil {
		return fmt.Errorf("playbooks: %w", err)
	}

	// Gameservers.
	if a.Gameservers, err = gameservers.New(gameservers.Options{DB: d.Pool, Agent: &gameservers.GatewayAgent{GW: a.Gateway},
		Jobs: a.Jobs, JobGet: a.Jobs, Sealer: d.Sealer, Config: cfg.Gameservers,
		Log: d.Log.With("component", "gameservers")}); err != nil {
		return fmt.Errorf("gameservers: %w", err)
	}
	if err := a.Gameservers.RegisterJobs(a.Jobs); err != nil {
		return fmt.Errorf("gameservers: %w", err)
	}
	gsTickets := gameserversapi.NewTicketStore(a.Gameservers.Config().Console)
	if a.GameserversAPI, err = gameserversapi.New(gameserversapi.Options{Service: a.Gameservers, Servers: d.Q, Audit: d.Audit,
		Tickets: gsTickets, FreshMFAWindow: cfg.Auth.FreshMFAWindow.Duration, Log: apiLog}); err != nil {
		return fmt.Errorf("gameservers: %w", err)
	}
	if a.GameserversWS, err = gameserversapi.NewWSHandler(gameserversapi.WSOptions{
		Config: a.Gameservers.Config(), PublicURL: cfg.PublicURL, Tickets: gsTickets, Auth: d.Auth,
		Opener: &gameserversapi.BrokerConsoleOpener{Broker: a.Streams, Signer: a.Signer,
			Purpose: agentv1.StreamPurpose_STREAM_PURPOSE_GAMESERVER_CONSOLE, TTL: cfg.Agent.ActionTTL.Duration},
		Audit: d.Audit, Log: d.Log.With("component", "gameservers.ws"), RecheckInterval: cfg.Auth.StreamRecheckInterval.Duration,
	}); err != nil {
		return fmt.Errorf("gameservers: %w", err)
	}

	// Backups (failed runs and restore tests are published as alert
	// events) and Velero.
	backupMetrics := backups.NewMetrics()
	if a.Backups, err = backups.New(cfg.Backups, backups.Options{DB: d.Pool, Sealer: d.Sealer,
		Agent: backups.GatewayAgent{GW: a.Gateway}, Queue: a.Jobs, Publisher: a.BackupEvents, Metrics: backupMetrics,
		Log: d.Log.With("component", "backups")}); err != nil {
		return fmt.Errorf("backups: %w", err)
	}
	a.Telemetry.Registry().MustRegister(backupMetrics.Collectors()...)
	a.Telemetry.Registry().MustRegister(a.Backups.OverdueCollector(cfg.Jobs.MetricsQueryTimeout.Duration), a.BackupEvents.DroppedCollector())
	if err := a.Backups.RegisterJobs(a.Jobs); err != nil {
		return fmt.Errorf("backups: %w", err)
	}
	a.Velero = velero.New(cfg.Velero, velero.TunnelClients{Factory: a.K8sFactory})
	if a.BackupsAPI, err = backupsapi.New(backupsapi.Options{Backups: a.Backups, Velero: a.Velero, Audit: d.Audit,
		FreshMFAWindow: cfg.Auth.FreshMFAWindow.Duration, Log: apiLog}); err != nil {
		return fmt.Errorf("backups: %w", err)
	}

	// Cluster type plugins.
	pluginAgent := clustertools.NewGatewayAgent(a.Gateway)
	providers, err := plugins.New(cfg.ClusterPlugins, pluginAgent)
	if err != nil {
		return fmt.Errorf("cluster plugins: %w", err)
	}
	if err := providers.Register(types); err != nil {
		return fmt.Errorf("cluster plugins: %w", err)
	}
	if a.ClusterPlugins, err = clusterpluginsapi.New(clusterpluginsapi.Deps{
		Clusters: clusterpluginsapi.DBLoader{Q: d.Q, Agents: a.Gateway}, Plugins: providers, Audit: d.Audit, Log: apiLog,
		FreshMFAWindow: cfg.Auth.FreshMFAWindow.Duration,
		Plans: &clusterpluginsapi.PlanDeps{
			Planner: providers, Members: clusterpluginsapi.DBMembers{Q: d.Q, Agents: a.Gateway}, Jobs: a.Jobs, JobsDB: d.Pool,
			Agent: pluginAgent, SecretTTL: cfg.ClusterPlugins.PlanSecretTTL.Duration,
		},
	}); err != nil {
		return fmt.Errorf("cluster plugins: %w", err)
	}
	if err := a.ClusterPlugins.RegisterJobs(a.Jobs); err != nil {
		return fmt.Errorf("cluster plugins: %w", err)
	}
	return nil
}

// runPhase3 starts the background work of the Phase 3 components; it
// returns at once (bg is awaited by Serve).
func (a *App) runPhase3(ctx context.Context, bg *sync.WaitGroup) {
	bg.Go(func() { a.APITokens.RunCleanup(ctx) })
	bg.Go(func() { a.Playbooks.RunLoop(ctx) })
	if a.Cfg.Gameservers.Enabled {
		bg.Go(func() { a.Gameservers.RunScheduler(ctx) })
	}
	if a.Cfg.Backups.Enabled {
		bg.Go(func() { a.Backups.RunScheduler(ctx) })
	}
	// The event sources feed the evaluator (single panel instance).
	if a.Cfg.Alerts.Enabled {
		bg.Go(func() { a.RestartLoops.Run(ctx) })
		bg.Go(func() { a.BackupEvents.Run(ctx) })
	}
}
