import { InjectionToken } from '@angular/core';
import defaults from './k8s-provisioning-settings.json';

/** Limits and defaults of the upgrade dialog (mirroring the panel validation). */
export interface UpgradeSettings {
  readonly defaultBatchSize: number;
  readonly batchSizeMax: number;
  readonly defaultMaxFailures: number;
  readonly maxFailuresMax: number;
  readonly defaultPauseSeconds: number;
  readonly pauseMaxSeconds: number;
  /** Upper bound of the per-node health wait; 0 in the form uses the panel default. */
  readonly healthWaitMaxSeconds: number;
}

/**
 * Settings of the Kubernetes provisioning feature. The defaults live in
 * `k8s-provisioning-settings.json` next to this file, so nothing is
 * hard-wired in the components; tests and a later runtime configuration
 * override them through {@link K8S_PROVISIONING_SETTINGS}.
 */
export interface K8sProvisioningSettings {
  /**
   * Route of the Kubernetes area: the wizard links back to it, and a created
   * cluster opens at `<kubernetesPath>/<cluster id>`.
   */
  readonly kubernetesPath: string;
  /** Client-side upper bound of selected servers (panel: provisioning.max_nodes). */
  readonly maxNodes: number;
  /** Interval in which a running provisioning run is reloaded, in milliseconds. */
  readonly runPollMs: number;
  /** Automatic reload of the snapshot list, in milliseconds; 0 disables it. */
  readonly snapshotRefreshMs: number;
  /** Format of a TOTP code (fresh second factor). */
  readonly totpPattern: string;
  readonly upgrade: UpgradeSettings;
  /** Maximum length of a manual snapshot name. */
  readonly snapshotNameMaxLength: number;
}

/** The settings shipped with the build. */
export const DEFAULT_K8S_PROVISIONING_SETTINGS: K8sProvisioningSettings = defaults;

/** Injection token for the active {@link K8sProvisioningSettings}. */
export const K8S_PROVISIONING_SETTINGS = new InjectionToken<K8sProvisioningSettings>(
  'K8S_PROVISIONING_SETTINGS',
  { providedIn: 'root', factory: () => DEFAULT_K8S_PROVISIONING_SETTINGS },
);
