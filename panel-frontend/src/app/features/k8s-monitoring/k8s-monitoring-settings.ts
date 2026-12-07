import { InjectionToken } from '@angular/core';
import defaults from './k8s-monitoring-settings.json';

/** Router paths for links from problems into other views. */
export interface ExplorerLinkSettings {
  /**
   * Pod and PVC problems link into the resource explorer of the cluster
   * detail (route `kubernetes/:id/explorer/…`). While false they carry no link.
   */
  readonly enabled: boolean;
  /** Placeholders: {cluster}, {namespace}, {name}. */
  readonly podPath: string;
  readonly pvcPath: string;
  /** Placeholders: {cluster}, {group}, {version}, {resource}, {namespace}, {name}. */
  readonly objectPath: string;
  /** Node detail of features/k8s-nodes (route `kubernetes/:id/nodes/:node`). Empty: no link. */
  readonly nodePath: string;
}

/**
 * Settings of the Kubernetes monitoring. The defaults live in
 * `k8s-monitoring-settings.json` next to this file, so nothing is
 * hard-wired in the components; tests and a later runtime configuration
 * override them through {@link K8S_MONITORING_SETTINGS}.
 */
export interface K8sMonitoringSettings {
  /** First reconnect delay after WatchClusterHealth broke, in milliseconds. */
  readonly watchBackoffInitialMs: number;
  readonly watchBackoffMaxMs: number;
  /** Failed stream attempts in a row before GetClusterHealth is polled instead. */
  readonly watchFailuresBeforePolling: number;
  readonly pollIntervalMs: number;
  /** While polling, the stream is tried again after this time. */
  readonly streamRetryMs: number;
  /** Reload of the usage charts, in milliseconds; 0 disables it. */
  readonly historyRefreshMs: number;
  /** Ranges offered for the charts, keys of `rangeSeconds`. */
  readonly historyRanges: readonly string[];
  readonly defaultHistoryRange: string;
  readonly rangeSeconds: Readonly<Record<string, number>>;
  /** At most this many problems are rendered. */
  readonly maxProblems: number;
  readonly usageWarnPercent: number;
  readonly usageDangerPercent: number;
  /** Reload of the compact health widget of the cluster list; 0 disables it. */
  readonly widgetRefreshMs: number;
  readonly explorer: ExplorerLinkSettings;
}

/** The settings shipped with the build. */
export const DEFAULT_K8S_MONITORING_SETTINGS: K8sMonitoringSettings = defaults;

/** Injection token for the active {@link K8sMonitoringSettings}. */
export const K8S_MONITORING_SETTINGS = new InjectionToken<K8sMonitoringSettings>(
  'K8S_MONITORING_SETTINGS',
  { providedIn: 'root', factory: () => DEFAULT_K8S_MONITORING_SETTINGS },
);
