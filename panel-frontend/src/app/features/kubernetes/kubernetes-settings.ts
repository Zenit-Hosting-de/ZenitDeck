import { InjectionToken } from '@angular/core';
import defaults from './kubernetes-settings.json';

/**
 * Settings of the Kubernetes feature. The defaults live in
 * `kubernetes-settings.json` next to this file, so nothing is hard-wired in
 * the components; tests and a later runtime configuration override them
 * through {@link KUBERNETES_SETTINGS}. The patterns mirror the panel
 * validation (`panel/internal/k8s`); the panel validates again.
 */
export interface KubernetesSettings {
  /** Automatic reload of the cluster list, in milliseconds; 0 disables it. */
  readonly listRefreshMs: number;
  /** Automatic reload of the detail page, in milliseconds; 0 disables it. */
  readonly detailRefreshMs: number;
  /** Interval in which the import wizard asks whether the cluster agent connected. */
  readonly importPollMs: number;
  /** Lifetimes offered in the kubeconfig dialog, in seconds (panel: at most `kubernetes.kubeconfig_token_max_ttl`). */
  readonly kubeconfigTtlOptionsSeconds: readonly number[];
  /** Preselected lifetime (panel default `kubernetes.kubeconfig_token_ttl`, 8 h). */
  readonly kubeconfigDefaultTtlSeconds: number;
  readonly kubeconfigNameMaxLength: number;
  readonly clusterNameMaxLength: number;
  /** DNS label (CreateImport). */
  readonly clusterNamePattern: string;
  /** Namespace of a RoleBinding (DNS label). */
  readonly namespacePattern: string;
  /** Name of a ClusterRole. */
  readonly clusterRolePattern: string;
  /** ZenitDeck username (impersonated as zenitdeck:user:<name>). */
  readonly usernamePattern: string;
  /** ZenitDeck roles that can be bound (zenitdeck:role:<role>). */
  readonly roles: readonly string[];
  /** Appended to the cluster name for the downloaded kubeconfig. */
  readonly kubeconfigFileSuffix: string;
}

/** The settings shipped with the build. */
export const DEFAULT_KUBERNETES_SETTINGS: KubernetesSettings = defaults;

/** Injection token for the active {@link KubernetesSettings}. */
export const KUBERNETES_SETTINGS = new InjectionToken<KubernetesSettings>('KUBERNETES_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_KUBERNETES_SETTINGS,
});
