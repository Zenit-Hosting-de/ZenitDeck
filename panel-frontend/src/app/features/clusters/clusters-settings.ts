import { InjectionToken } from '@angular/core';
import defaults from './clusters-settings.json';

/**
 * Input bounds checked before a request is sent. They mirror the panel
 * defaults (`drift.*`, `clustertypes`); the panel validates again.
 */
export interface ClusterLimits {
  readonly nameMaxLength: number;
  readonly descriptionMaxLength: number;
  /** Roles per member (panel: 16). */
  readonly rolesPerMember: number;
  readonly itemNameMaxLength: number;
  /** `drift.max_sysctl_keys` */
  readonly sysctlKeysMax: number;
  readonly sysctlValueMaxLength: number;
  /** `drift.max_ntp_servers` */
  readonly ntpServersMax: number;
  readonly ntpMaxOffsetSeconds: number;
  /** `drift.max_packages` */
  readonly packagesMax: number;
  /** `drift.max_spec_bytes` */
  readonly specMaxBytes: number;
}

/** Bounds of the maintenance dialog (panel `maintenance.*`). */
export interface MaintenanceSettings {
  /** `maintenance.max_duration` in days. */
  readonly maxDurationDays: number;
  /** `maintenance.max_reason_length` */
  readonly reasonMaxLength: number;
  /** Preselected duration of a new window, in hours. */
  readonly defaultDurationHours: number;
}

/**
 * Settings of the clusters feature. The defaults live in
 * `clusters-settings.json` next to this file, so nothing is hard-wired in the
 * components; tests and a later runtime configuration override them through
 * {@link CLUSTERS_SETTINGS}.
 */
export interface ClustersSettings {
  /** Automatic reload of the cluster list, in milliseconds; 0 disables it. */
  readonly listRefreshMs: number;
  /** Automatic reload of health and drift on the detail page, in milliseconds; 0 disables it. */
  readonly detailRefreshMs: number;
  /** Parallel GetClusterHealth calls of the list. */
  readonly healthConcurrency: number;
  readonly limits: ClusterLimits;
  readonly maintenance: MaintenanceSettings;
}

/** The settings shipped with the build. */
export const DEFAULT_CLUSTERS_SETTINGS: ClustersSettings = defaults;

/** Injection token for the active {@link ClustersSettings}. */
export const CLUSTERS_SETTINGS = new InjectionToken<ClustersSettings>('CLUSTERS_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_CLUSTERS_SETTINGS,
});
