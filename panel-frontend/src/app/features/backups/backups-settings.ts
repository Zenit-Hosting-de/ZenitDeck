import { InjectionToken } from '@angular/core';
import defaults from './backups-settings.json';

/** A schedule preset; the label comes from `TEXTE.backups.zeitplan.presets[key]`. */
export interface SchedulePreset {
  readonly key: string;
  /** Five field cron expression; empty = manual only. */
  readonly cron: string;
}

/** Retention policy (snapshots kept per bucket). */
export interface RetentionSettings {
  readonly keepLast: number;
  readonly keepDaily: number;
  readonly keepWeekly: number;
  readonly keepMonthly: number;
  readonly keepYearly: number;
}

/**
 * Settings of the backup feature. The defaults live in
 * `backups-settings.json`, so nothing is hard-wired in the components; tests
 * and a later runtime configuration override them through
 * {@link BACKUPS_SETTINGS}. The panel and the agent validate every value again.
 */
export interface BackupsSettings {
  /** Target and job names. */
  readonly namePattern: string;
  /** S3 endpoint (scheme://host[:port]); http:// must be allowed by the panel. */
  readonly endpointPattern: string;
  readonly bucketPattern: string;
  readonly prefixPattern: string;
  readonly regionPattern: string;
  /** Source labels (unique per job). */
  readonly labelPattern: string;
  readonly dbNamePattern: string;
  /** Databases that are created on restore (plain identifiers). */
  readonly dbIdentifierPattern: string;
  readonly dbUserPattern: string;
  /** Logical cluster role filter. */
  readonly rolePattern: string;
  readonly maxSources: number;
  readonly maxPatterns: number;
  readonly defaultTimezone: string;
  /** Time zones offered by the job editor. */
  readonly timezones: readonly string[];
  readonly schedulePresets: readonly SchedulePreset[];
  readonly restoreTestPresets: readonly SchedulePreset[];
  /** Retention preset for new jobs. */
  readonly defaultRetention: RetentionSettings;
  readonly retentionMax: number;
  /** Directory below which the restore dialog proposes a target path. */
  readonly restoreRoot: string;
  readonly runsPageSize: number;
  readonly snapshotLimit: number;
  /** Automatic reload of jobs and runs in milliseconds; 0 disables it. */
  readonly listRefreshMs: number;
  readonly veleroNamePattern: string;
  readonly veleroNamespacePattern: string;
  readonly veleroDefaultTtlHours: number;
}

/** The settings shipped with the build. */
export const DEFAULT_BACKUPS_SETTINGS: BackupsSettings = defaults;

/** Injection token for the active {@link BackupsSettings}. */
export const BACKUPS_SETTINGS = new InjectionToken<BackupsSettings>('BACKUPS_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_BACKUPS_SETTINGS,
});
