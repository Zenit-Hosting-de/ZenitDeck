import { InjectionToken } from '@angular/core';
import defaults from './rollouts-settings.json';

/** Preselected values of the strategy form. */
export interface StrategyDefaults {
  readonly batchSize: number;
  readonly maxFailures: number;
  readonly pauseBetweenSeconds: number;
  readonly requireOnline: boolean;
  readonly waitSeconds: number;
}

/** Bounds the strategy form enforces before a request is sent (the panel checks again). */
export interface StrategyLimits {
  readonly batchSizeMax: number;
  readonly maxFailuresMax: number;
  readonly pauseMaxSeconds: number;
  readonly waitMaxSeconds: number;
  /** Maximum number of systemd units in the health check. */
  readonly unitsMax: number;
  readonly unitMaxLength: number;
}

/** Bounds of the "Rollout starten" dialog (the panel checks again). */
export interface StartRolloutLimits {
  /** Maximum length of the optional display name. */
  readonly nameMaxLength: number;
  /** Upper bound of the reboot delay; 0 or 5..max seconds are accepted. */
  readonly rebootDelayMaxSeconds: number;
  /** Maximum number of explicitly selected servers. */
  readonly serversMax: number;
}

/** Reconnect behaviour of the WatchRollout stream. */
export interface RolloutWatchSettings {
  /** First reconnect delay after the stream broke, in milliseconds. */
  readonly backoffInitialMs: number;
  /** Upper bound of the exponential reconnect delay, in milliseconds. */
  readonly backoffMaxMs: number;
  /** Poll interval of GetRollout when the panel cannot stream, in milliseconds. */
  readonly pollMs: number;
}

/**
 * Settings of the rollouts feature. The defaults live in
 * `rollouts-settings.json` next to this file, so nothing is hard-wired in the
 * components; tests and a later runtime configuration override them through
 * {@link ROLLOUTS_SETTINGS}.
 */
export interface RolloutsSettings {
  /** Page size of ListRollouts. */
  readonly listPageSize: number;
  /** Automatic reload of the rollout list, in milliseconds; 0 disables it. */
  readonly listRefreshMs: number;
  readonly watch: RolloutWatchSettings;
  readonly strategy: {
    readonly defaults: StrategyDefaults;
    readonly limits: StrategyLimits;
  };
  readonly start: StartRolloutLimits;
}

/** The settings shipped with the build. */
export const DEFAULT_ROLLOUTS_SETTINGS: RolloutsSettings = defaults;

/** Injection token for the active {@link RolloutsSettings}. */
export const ROLLOUTS_SETTINGS = new InjectionToken<RolloutsSettings>('ROLLOUTS_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_ROLLOUTS_SETTINGS,
});
