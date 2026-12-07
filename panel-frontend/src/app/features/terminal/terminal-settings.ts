import { InjectionToken } from '@angular/core';
import defaults from './terminal-settings.json';

/**
 * Settings of the web terminal feature. The defaults live in
 * `terminal-settings.json` next to this file, so nothing is hard-wired in the
 * components; tests and a later runtime configuration override them through
 * {@link TERMINAL_SETTINGS}.
 */
export interface TerminalSettings {
  /** WebSocket path used when CreateTerminalTicket returns none. */
  readonly websocketPath: string;
  /** Size requested while the terminal area cannot be measured yet. */
  readonly defaultCols: number;
  readonly defaultRows: number;
  /** Upper bound of columns and rows (panel limit). */
  readonly maxSize: number;
  /** Delay after the last size change of the terminal area before a resize is sent, in milliseconds. */
  readonly resizeDebounceMs: number;
  /** Lines kept in the terminal view; older ones fall out. */
  readonly scrollbackLines: number;
  /** Local accounts offered in the login user field; free input stays possible. Empty value = agent default. */
  readonly loginUsers: readonly string[];
  /** Pattern of a login user name (regular expression source, same rule as panel and agent). */
  readonly loginUserPattern: string;
  /** Interval of the application keepalive {"type":"ping"}, in milliseconds; 0 disables it. */
  readonly pingIntervalMs: number;
  /** Refresh interval of the duration in the status bar, in milliseconds. */
  readonly durationTickMs: number;
  /** Sessions per page of the session list (panel maximum 200). */
  readonly sessionsPageSize: number;
  /** Playback speeds offered in the replay (at most four, z-segment). */
  readonly replaySpeeds: readonly number[];
  /** Pauses in a recording longer than this are shortened to it during replay, in seconds; 0 keeps them. */
  readonly replayMaxIdleSeconds: number;
  /** Largest recording the replay loads into the browser, in bytes. */
  readonly replayMaxBytes: number;
}

/** The settings shipped with the build. */
export const DEFAULT_TERMINAL_SETTINGS: TerminalSettings = defaults;

/** Injection token for the active {@link TerminalSettings}. */
export const TERMINAL_SETTINGS = new InjectionToken<TerminalSettings>('TERMINAL_SETTINGS', {
  providedIn: 'root',
  factory: () => DEFAULT_TERMINAL_SETTINGS,
});
