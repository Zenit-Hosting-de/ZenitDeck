import { InjectionToken } from '@angular/core';
import defaults from './app-settings.json';

/** Settings of the live metrics and the history charts. */
export interface MetricsSettings {
  /** First reconnect delay after the WatchLatest stream broke, in milliseconds. */
  readonly watchBackoffInitialMs: number;
  /** Upper bound of the exponential reconnect delay, in milliseconds. */
  readonly watchBackoffMaxMs: number;
  /** Consecutive stream failures after which GetLatest is polled instead. */
  readonly watchFailuresBeforePolling: number;
  /** Interval of the GetLatest polling fallback, in milliseconds. */
  readonly pollIntervalMs: number;
  /** While polling, how often the stream is tried again, in milliseconds. */
  readonly streamRetryMs: number;
  /** Age after which a sample counts as outdated and is shown muted, in milliseconds. */
  readonly staleAfterMs: number;
  /** Usage in percent from which a meter warns. */
  readonly warnPercent: number;
  /** Usage in percent from which a meter shows danger. */
  readonly dangerPercent: number;
  /** Ranges offered for the history charts, in seconds. */
  readonly historyRangesSeconds: readonly number[];
  /** Range preselected on the detail page, in seconds; one of the offered ranges. */
  readonly historyDefaultRangeSeconds: number;
  /** Interval in which the history charts reload, in milliseconds. */
  readonly historyRefreshMs: number;
}

/** Settings of the agent certificate and clock checks on the server pages. */
export interface AgentHealthSettings {
  /**
   * Time after the certificate's renewal due date after which the renewal
   * counts as overdue and the server pages warn, in milliseconds.
   */
  readonly certRenewalGraceMs: number;
  /** Absolute clock offset of a connected agent from which the detail page warns, in milliseconds. */
  readonly clockSkewWarnMs: number;
}

/**
 * Frontend settings. The defaults live in `app-settings.json` next to this file,
 * so nothing is hard-wired in components; tests and future runtime configuration
 * override them through the {@link APP_SETTINGS} token.
 */
export interface AppSettings {
  /** Interval of the automatic refresh of the server overview, in milliseconds. */
  readonly serverListRefreshMs: number;
  /** Lifetimes offered when creating an enrollment token, in seconds. */
  readonly enrollTokenTtlOptionsSeconds: readonly number[];
  /** Lifetime preselected in the "add server" dialog, in seconds. */
  readonly enrollTokenDefaultTtlSeconds: number;
  /**
   * Interval in which the "add server" dialog asks ListServers whether the
   * new server has registered, in milliseconds; polling ends when the token
   * expires or the dialog closes.
   */
  readonly enrollRegistrationPollMs: number;
  /**
   * Interval of the automatic refresh of the open enrollment tokens on the
   * server overview, in milliseconds; expired tokens also leave the list
   * locally at their expiry time.
   */
  readonly enrollTokensRefreshMs: number;
  /** Maximum length of a server name. */
  readonly serverNameMaxLength: number;
  /** Maximum length of a label key. */
  readonly labelKeyMaxLength: number;
  /** Maximum length of a label value. */
  readonly labelValueMaxLength: number;
  /** Pattern a TOTP code has to match before it is sent (regular expression source). */
  readonly totpPattern: string;
  /** BCP 47 locale used for dates and numbers. */
  readonly locale: string;
  /** Live metrics and history charts. */
  readonly metrics: MetricsSettings;
  /** Agent certificate and clock checks. */
  readonly agentHealth: AgentHealthSettings;
}

/** The settings shipped with the build. */
export const DEFAULT_APP_SETTINGS: AppSettings = defaults;

/** Injection token for the active {@link AppSettings}. */
export const APP_SETTINGS = new InjectionToken<AppSettings>('APP_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_APP_SETTINGS,
});
