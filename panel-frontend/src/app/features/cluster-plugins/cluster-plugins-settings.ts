import { InjectionToken } from '@angular/core';
import defaults from './cluster-plugins-settings.json';

/**
 * Settings of the cluster plugin status views. Defaults live in
 * `cluster-plugins-settings.json`; tests and a later runtime configuration
 * override them through {@link CLUSTER_PLUGINS_SETTINGS}.
 */
export interface ClusterPluginsSettings {
  /** Automatic refresh of the plugin status in ms; 0 disables it. */
  readonly refreshMs: number;
  /** Cluster types (logical_clusters.type) that have a plugin status. */
  readonly pluginTypes: readonly string[];
  /** Mirrors clustertools.PatroniNameRe of the panel. */
  readonly patroniMemberPattern: string;
  /** Mirrors clustertools.SentinelMasterRe of the panel. */
  readonly redisMasterPattern: string;
  /** Replication lag from which a Patroni replica is highlighted; mirrors cluster_plugins.patroni.max_lag_bytes. */
  readonly patroniLagWarnBytes: number;
}

/** The settings shipped with the build. */
export const DEFAULT_CLUSTER_PLUGINS_SETTINGS: ClusterPluginsSettings = defaults;

/** Injection token for the active {@link ClusterPluginsSettings}. */
export const CLUSTER_PLUGINS_SETTINGS = new InjectionToken<ClusterPluginsSettings>(
  'CLUSTER_PLUGINS_SETTINGS',
  { providedIn: 'root', factory: () => DEFAULT_CLUSTER_PLUGINS_SETTINGS },
);
