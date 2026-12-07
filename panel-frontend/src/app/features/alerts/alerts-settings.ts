import { InjectionToken } from '@angular/core';
import defaults from './alerts-settings.json';

/** Limits and defaults of the rule dialog. */
export interface AlertRuleSettings {
  readonly nameMaxLength: number;
  readonly descriptionMaxLength: number;
  /** Upper bound of "for" and auto-resolve durations, in seconds. */
  readonly forSecondsMax: number;
  /** Duration preselected for a new rule, in seconds. */
  readonly forSecondsDefault: number;
  /** Upper bound of the repeat interval, in seconds. */
  readonly repeatSecondsMax: number;
  /** Repeat interval preselected for a new rule, in seconds. */
  readonly repeatSecondsDefault: number;
  /** Upper bound of a load-per-CPU threshold. */
  readonly loadMax: number;
  /** Upper bound of a network threshold, in bytes per second. */
  readonly rateMax: number;
  readonly unitPatternMaxLength: number;
  readonly unitPatternsMax: number;
  readonly mountMaxLength: number;
  readonly eventKindMaxLength: number;
  /** Threshold preselected when the user picks a metric. */
  readonly defaults: Readonly<Record<string, number>>;
}

/** Limits and defaults of the channel dialog. */
export interface AlertChannelSettings {
  readonly nameMaxLength: number;
  readonly smtpDefaultPort: number;
  readonly smtpMaxRecipients: number;
  readonly secretMaxLength: number;
  readonly hostMaxLength: number;
  readonly addressMaxLength: number;
}

/**
 * Settings of the "Alarme" area. The defaults live in `alerts-settings.json`
 * next to this file, so nothing is hard-wired in the components; tests and a
 * later runtime configuration override them through {@link ALERTS_SETTINGS}.
 */
export interface AlertsSettings {
  /** First reconnect delay after the WatchAlerts stream broke, in milliseconds. */
  readonly watchBackoffInitialMs: number;
  /** Upper bound of the exponential reconnect delay, in milliseconds. */
  readonly watchBackoffMaxMs: number;
  /** Consecutive stream failures after which ListAlerts is polled instead. */
  readonly watchFailuresBeforePolling: number;
  /** Interval of the ListAlerts polling fallback, in milliseconds. */
  readonly pollIntervalMs: number;
  /** While polling, how often the stream is tried again, in milliseconds. */
  readonly streamRetryMs: number;
  /** Page size for the open alerts (the panel caps it at 200). */
  readonly openLimit: number;
  /** Number of resolved alerts kept in the "zuletzt behoben" list. */
  readonly resolvedLimit: number;
  /** Maximum length of acknowledge and silence comments. */
  readonly commentMaxLength: number;
  /** Silence durations offered, in seconds. */
  readonly silenceDurationsSeconds: readonly number[];
  /** Duration preselected in the silence dialog, in seconds. */
  readonly silenceDefaultSeconds: number;
  /** How far in the future a silence may end, in days. */
  readonly silenceMaxDays: number;
  readonly rules: AlertRuleSettings;
  readonly channels: AlertChannelSettings;
}

/** The settings shipped with the build. */
export const DEFAULT_ALERTS_SETTINGS: AlertsSettings = defaults;

/** Injection token for the active {@link AlertsSettings}. */
export const ALERTS_SETTINGS = new InjectionToken<AlertsSettings>('ALERTS_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_ALERTS_SETTINGS,
});
