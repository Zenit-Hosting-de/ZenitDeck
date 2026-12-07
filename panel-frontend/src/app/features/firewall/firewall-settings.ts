import { InjectionToken } from '@angular/core';
import defaults from './firewall-settings.json';

/**
 * Input limits of the rule editor. They mirror the panel configuration
 * (`firewall.max_rules`, `max_ports_per_rule`, `max_addresses_per_rule`,
 * `max_comment_length`); the panel and the agent check every value again.
 */
export interface FirewallLimits {
  readonly maxRules: number;
  readonly maxPortsPerRule: number;
  readonly maxAddressesPerRule: number;
  readonly maxCommentLength: number;
  /** Template names: [A-Za-z0-9][A-Za-z0-9._ -]*, at most this many characters. */
  readonly templateNameMaxLength: number;
  readonly descriptionMaxLength: number;
}

/**
 * Settings of the firewall feature. The defaults live in
 * `firewall-settings.json` next to this file, so nothing is hard-wired in the
 * components; tests and a later runtime configuration override them through
 * {@link FIREWALL_SETTINGS}.
 */
export interface FirewallSettings {
  /**
   * Rollback timeouts offered in the apply dialog, in seconds. They have to
   * lie inside the panel's `min_rollback_after`..`max_rollback_after`
   * (default 30..600 s, SECURITY.md 4.3).
   */
  readonly rollbackOptionsSeconds: readonly number[];
  /** Preselected rollback timeout (panel default `default_rollback_after`). */
  readonly defaultRollbackSeconds: number;
  /** Interval of GetApplyStatus while an apply is in progress, in milliseconds. */
  readonly statusPollMs: number;
  /** Upper bound of the polling interval after failed status calls, in milliseconds. */
  readonly statusPollMaxBackoffMs: number;
  /** Number of recent applies listed in the tab. */
  readonly appliesListLimit: number;
  /** Pattern a TOTP code has to match before it is sent (regular expression source). */
  readonly totpPattern: string;
  readonly limits: FirewallLimits;
}

/** The settings shipped with the build. */
export const DEFAULT_FIREWALL_SETTINGS: FirewallSettings = defaults;

/** Injection token for the active {@link FirewallSettings}. */
export const FIREWALL_SETTINGS = new InjectionToken<FirewallSettings>('FIREWALL_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_FIREWALL_SETTINGS,
});
