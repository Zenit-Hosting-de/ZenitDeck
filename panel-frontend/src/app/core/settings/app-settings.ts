import { InjectionToken } from '@angular/core';
import defaults from './app-settings.json';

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
  /** Maximum length of a server name. */
  readonly serverNameMaxLength: number;
  /** Maximum length of a label key. */
  readonly labelKeyMaxLength: number;
  /** Maximum length of a label value. */
  readonly labelValueMaxLength: number;
  /** BCP 47 locale used for dates and numbers. */
  readonly locale: string;
}

/** The settings shipped with the build. */
export const DEFAULT_APP_SETTINGS: AppSettings = defaults;

/** Injection token for the active {@link AppSettings}. */
export const APP_SETTINGS = new InjectionToken<AppSettings>('APP_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_APP_SETTINGS,
});
