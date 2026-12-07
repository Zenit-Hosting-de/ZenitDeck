package main

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"

	"github.com/zenit-hosting-de/zenitdeck/agent/internal/actions"
	actbackups "github.com/zenit-hosting-de/zenitdeck/agent/internal/actions/backups"
	actclustertools "github.com/zenit-hosting-de/zenitdeck/agent/internal/actions/clustertools"
	actcontainers "github.com/zenit-hosting-de/zenitdeck/agent/internal/actions/containers"
	actgameservers "github.com/zenit-hosting-de/zenitdeck/agent/internal/actions/gameservers"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/backups"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/clustertools"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/config"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/containers"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/gameservers"
	"github.com/zenit-hosting-de/zenitdeck/agent/internal/journal"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// phase3Config returns the containers, gameservers, backups and cluster
// tools sections with their default state locations moved below stateDir
// when the agent runs with a non-default state directory (tests,
// unprivileged runs), as for the package and Kubernetes state.
func phase3Config(cfg config.Config, stateDir string) config.Config {
	if stateDir == config.DefaultStateDir {
		return cfg
	}
	cfg.Containers = cfg.Containers.WithDefaults()
	if cfg.Containers.ComposeDir == containers.DefaultComposeDir {
		cfg.Containers.ComposeDir = filepath.Join(stateDir, "compose")
	}
	cfg.Gameservers = cfg.Gameservers.WithDefaults()
	if cfg.Gameservers.StateDir == gameservers.DefaultStateDir {
		cfg.Gameservers.StateDir = filepath.Join(stateDir, "gameservers")
	}
	cfg.Backups.ApplyDefaults()
	if cfg.Backups.StagingDir == backups.DefaultStagingDir {
		cfg.Backups.StagingDir = filepath.Join(stateDir, "backups")
		cfg.Backups.ResticCacheDir = filepath.Join(cfg.Backups.StagingDir, "restic-cache")
	}
	if cfg.ClusterTools.Keepalived.StatePath == clustertools.DefaultConfig().Keepalived.StatePath {
		cfg.ClusterTools.Keepalived.StatePath = filepath.Join(stateDir, "clustertools", "keepalived.json")
	}
	return cfg
}

// registerPhase3 creates the container, gameserver, backup and cluster tool
// backends and registers their action and stream handlers. The handlers are
// always registered; the dispatcher's policy check (policy.containers,
// gameservers, backups, clustertools) rejects actions of a switched-off
// capability, including stream authorizations. Backends connect lazily, so
// a host without Docker, SteamCMD, restic or the cluster tools still starts.
func (f *features) registerPhase3(ctx context.Context, cfg config.Config, stateDir string, d *actions.Dispatcher,
	jr *journal.Journal, log *slog.Logger,
) error {
	cfg = phase3Config(cfg, stateDir)

	csvc, err := containers.New(cfg.Containers, nil, log.With("component", "containers"))
	if err != nil {
		return fmt.Errorf("containers: %w", err)
	}
	actcontainers.Register(d, csvc)
	actcontainers.RegisterStreams(f.streams, csvc,
		agentv1.StreamPurpose_STREAM_PURPOSE_CONTAINER_LOGS, agentv1.StreamPurpose_STREAM_PURPOSE_CONTAINER_EXEC)
	if cfg.Policy.Containers {
		// Container restarts and exits feed the panel's restart-loop alerts.
		go csvc.WatchEvents(ctx, f.events.send)
	}

	gs, err := gameservers.New(cfg.Gameservers, gameservers.Options{Log: log.With("component", "gameservers")})
	if err != nil {
		return fmt.Errorf("gameservers: %w", err)
	}
	actgameservers.Register(d, gs)
	actgameservers.RegisterStreams(f.streams, gs, jr, agentv1.StreamPurpose_STREAM_PURPOSE_GAMESERVER_CONSOLE)

	bsvc, err := backups.New(cfg.Backups, backups.Options{Log: log.With("component", "backups")})
	if err != nil {
		return fmt.Errorf("backups: %w", err)
	}
	actbackups.Register(d, bsvc)

	ct, err := clustertools.New(cfg.ClusterTools, nil, log.With("component", "clustertools"))
	if err != nil {
		return fmt.Errorf("clustertools: %w", err)
	}
	actclustertools.Register(d, ct)
	return nil
}
