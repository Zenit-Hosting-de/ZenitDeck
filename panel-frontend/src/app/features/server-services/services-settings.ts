import { InjectionToken } from '@angular/core';
import defaults from './services-settings.json';

/** Settings of the journal view (query, live follow, line cap). */
export interface JournalSettings {
  /** Entries per QueryJournal call (initial load and "load older"); the panel caps it. */
  readonly queryLimit: number;
  /** Maximum number of entries kept in the view; older ones are dropped. */
  readonly maxLines: number;
  /** Past entries requested when the live follow (re)connects; duplicates are dropped. */
  readonly followBacklog: number;
  /** First reconnect delay after the follow stream broke, in milliseconds. */
  readonly followBackoffInitialMs: number;
  /** Upper bound of the exponential reconnect delay, in milliseconds. */
  readonly followBackoffMaxMs: number;
  /** Maximum length of the text filter (the panel rejects longer ones). */
  readonly grepMaxLength: number;
  /** Time ranges offered for queries, in seconds; 0 means "whole journal". */
  readonly rangesSeconds: readonly number[];
  /** Range preselected, in seconds; one of `rangesSeconds`. */
  readonly defaultRangeSeconds: number;
}

/**
 * Settings of the "Dienste" tab. The defaults live in `services-settings.json`
 * next to this file, so nothing is hard-wired in the components; tests and a
 * later runtime configuration override them through {@link SERVICES_SETTINGS}.
 */
export interface ServicesSettings {
  /** Interval of the automatic refresh of the unit list, in milliseconds; 0 disables it. */
  readonly unitListRefreshMs: number;
  /** Maximum length of the unit search. */
  readonly searchMaxLength: number;
  readonly journal: JournalSettings;
}

/** The settings shipped with the build. */
export const DEFAULT_SERVICES_SETTINGS: ServicesSettings = defaults;

/** Injection token for the active {@link ServicesSettings}. */
export const SERVICES_SETTINGS = new InjectionToken<ServicesSettings>('SERVICES_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_SERVICES_SETTINGS,
});
