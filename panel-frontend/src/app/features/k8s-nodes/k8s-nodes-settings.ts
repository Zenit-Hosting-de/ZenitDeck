import { InjectionToken } from '@angular/core';
import defaults from './k8s-nodes-settings.json';

/** Options of the drain dialog (mirrors `kubernetes_nodes.*` of the panel). */
export interface DrainSettings {
  readonly defaultDeleteEmptyDirData: boolean;
  readonly defaultForce: boolean;
  /** Smallest grace period; -1 means "the pods' own". */
  readonly gracePeriodMinSeconds: number;
  readonly gracePeriodMaxSeconds: number;
  /** Preselected timeout; 0 means the panel default (`kubernetes_nodes.drain_timeout`). */
  readonly defaultTimeoutSeconds: number;
  readonly timeoutMinSeconds: number;
  readonly timeoutMaxSeconds: number;
}

/** Validation of node labels (Kubernetes syntax, panel validates again). */
export interface NodeLabelSettings {
  readonly maxEntries: number;
  /** Keys starting with one of these are managed by Kubernetes and read-only. */
  readonly protectedPrefixes: readonly string[];
  /** Keys whose prefix ends with one of these domains are read-only too. */
  readonly protectedDomainSuffixes: readonly string[];
  /** Exceptions of the protected domains (role labels may be set). */
  readonly allowedPrefixes: readonly string[];
  /** Qualified name with optional DNS subdomain prefix. */
  readonly keyPattern: string;
  readonly keyPrefixMaxLength: number;
  readonly valuePattern: string;
}

/** Validation of node taints. */
export interface NodeTaintSettings {
  readonly maxEntries: number;
  readonly effects: readonly string[];
}

/**
 * Settings of the Kubernetes node management. The defaults live in
 * `k8s-nodes-settings.json` next to this file, so nothing is hard-wired in
 * the components; tests and a later runtime configuration override them
 * through {@link K8S_NODES_SETTINGS}.
 */
export interface K8sNodesSettings {
  /** Automatic reload of the node list, in milliseconds; 0 disables it. */
  readonly listRefreshMs: number;
  /** Automatic reload of the node detail, in milliseconds; 0 disables it. */
  readonly detailRefreshMs: number;
  /** Usage bars warn from this percentage of allocatable. */
  readonly usageWarnPercent: number;
  readonly usageDangerPercent: number;
  readonly drain: DrainSettings;
  readonly labels: NodeLabelSettings;
  readonly taints: NodeTaintSettings;
  /** Node names accepted in routes (DNS subdomain). */
  readonly nodeNamePattern: string;
  /** Label prefix that carries the node roles. */
  readonly rolePrefix: string;
  /** Pods shown per page in the node detail. */
  readonly podsPageSize: number;
}

/** The settings shipped with the build. */
export const DEFAULT_K8S_NODES_SETTINGS: K8sNodesSettings = defaults;

/** Injection token for the active {@link K8sNodesSettings}. */
export const K8S_NODES_SETTINGS = new InjectionToken<K8sNodesSettings>('K8S_NODES_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_K8S_NODES_SETTINGS,
});
