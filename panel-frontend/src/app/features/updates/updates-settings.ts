import { InjectionToken } from '@angular/core';
import defaults from './updates-settings.json';

/** Settings of the job progress view. */
export interface JobSettings {
  /** Maximum number of progress lines kept in the view; older ones are dropped. */
  readonly maxLines: number;
  /** First reconnect delay after the WatchJob stream broke, in milliseconds. */
  readonly watchBackoffInitialMs: number;
  /** Upper bound of the exponential reconnect delay, in milliseconds. */
  readonly watchBackoffMaxMs: number;
  /** Number of recent jobs listed in the tab. */
  readonly recentJobs: number;
  /** Interval in which the tab looks for queued/running jobs (scheduled installs); 0 disables it. */
  readonly activeJobPollMs: number;
}

/** Settings of the install dialog. */
export interface InstallSettings {
  /** Upper bound of selected packages (panel default `updates.max_names`). */
  readonly maxNames: number;
  /** A scheduled start must lie at least this many minutes in the future. */
  readonly scheduleMinLeadMinutes: number;
  /** A scheduled start must lie at most this many days ahead (panel `max_schedule_ahead`). */
  readonly scheduleMaxAheadDays: number;
  /** Preselected distance of a scheduled start from now, in minutes. */
  readonly defaultScheduleLeadMinutes: number;
}

/**
 * Settings of the updates feature. The defaults live in
 * `updates-settings.json` next to this file, so nothing is hard-wired in the
 * components; tests and a later runtime configuration override them through
 * {@link UPDATES_SETTINGS}.
 */
export interface UpdatesSettings {
  /** Automatic reload of the update state in the server tab, in milliseconds; 0 disables it. */
  readonly tabRefreshMs: number;
  /** Automatic reload of the fleet overview, in milliseconds; 0 disables it. */
  readonly fleetRefreshMs: number;
  /** Parallel RefreshUpdates calls of the bulk refresh. */
  readonly bulkRefreshConcurrency: number;
  /** Maximum length of the package search. */
  readonly searchMaxLength: number;
  readonly jobs: JobSettings;
  readonly install: InstallSettings;
  readonly reboot: {
    /** Delay before the agent reboots; 0 uses the panel default. */
    readonly delaySeconds: number;
  };
  readonly agentUpdate: {
    /** Upper bound of servers per UpdateAgents call (panel `updates.max_servers_per_request`). */
    readonly maxServers: number;
    /** Interval in which the result view polls the states of its jobs; 0 disables it. */
    readonly statusPollMs: number;
  };
}

/** The settings shipped with the build. */
export const DEFAULT_UPDATES_SETTINGS: UpdatesSettings = defaults;

/** Injection token for the active {@link UpdatesSettings}. */
export const UPDATES_SETTINGS = new InjectionToken<UpdatesSettings>('UPDATES_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_UPDATES_SETTINGS,
});
