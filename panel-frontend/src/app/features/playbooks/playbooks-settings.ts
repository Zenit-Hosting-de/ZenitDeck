import { InjectionToken } from '@angular/core';
import defaults from './playbooks-settings.json';

/**
 * Settings of the playbooks feature. The defaults live in
 * `playbooks-settings.json`, so nothing is hard-wired in the components;
 * tests override them through {@link PLAYBOOKS_SETTINGS}.
 */
export interface PlaybooksSettings {
  /** Page size of ListRuns. */
  readonly runsPageSize: number;
  /** Automatic reload of the run history, in milliseconds; 0 disables it. */
  readonly runsRefreshMs: number;
  /** Maximum length of a definition in the JSON view (the panel checks again). */
  readonly definitionMaxLength: number;
  /** OS families offered for "when" conditions of a step. */
  readonly osFamilies: readonly string[];
  /** Maximum number of entries of a list parameter. */
  readonly listItemsMax: number;
}

/** The settings shipped with the build. */
export const DEFAULT_PLAYBOOKS_SETTINGS: PlaybooksSettings = defaults;

/** Injection token for the active {@link PlaybooksSettings}. */
export const PLAYBOOKS_SETTINGS = new InjectionToken<PlaybooksSettings>('PLAYBOOKS_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_PLAYBOOKS_SETTINGS,
});
