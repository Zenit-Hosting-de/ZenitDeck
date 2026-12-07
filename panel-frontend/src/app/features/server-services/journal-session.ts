import { signal } from '@angular/core';
import type { JournalEntry } from '../../../gen/zenitdeck/agent/v1/services_pb';
import type { FollowJournalResponse } from '../../../gen/zenitdeck/api/v1/services_pb';
import { toDate } from '../../core/format';
import type { LogViewerEntry } from '../../placeholders/log-viewer/log-viewer';
import type { JournalFilter, JournalPage, JournalQueryParams } from './services-api';
import { isPermanent, servicesError, type ServicesErrorView } from './services-errors';
import type { JournalSettings } from './services-settings';

/**
 * State of the live follow:
 * - `off`: not following
 * - `connecting`: stream requested, no answer yet
 * - `live`: the FollowJournal stream is open
 * - `reconnecting`: the stream ended or broke, the next attempt waits for its backoff
 * - `failed`: stopped by an error that a retry cannot fix (see `followError`)
 */
export type FollowMode = 'off' | 'connecting' | 'live' | 'reconnecting' | 'failed';

/** What the session needs from the outside; injected so tests can fake time and API. */
export interface JournalDeps {
  query(params: JournalQueryParams, signal: AbortSignal): Promise<JournalPage>;
  follow(
    filter: JournalFilter,
    backlog: number,
    options: { signal: AbortSignal; onOpen: () => void },
  ): AsyncIterable<FollowJournalResponse>;
  /** Waits `ms` milliseconds; resolves early when `signal` aborts. */
  sleep(ms: number, signal: AbortSignal): Promise<void>;
  /** Current time in milliseconds. */
  now(): number;
  /** Called once when the panel answers `Unauthenticated`; the session stops afterwards. */
  onUnauthenticated(): void;
}

/** The part of {@link JournalSettings} the session uses. */
export type JournalSessionConfig = Pick<
  JournalSettings,
  'queryLimit' | 'maxLines' | 'followBacklog' | 'followBackoffInitialMs' | 'followBackoffMaxMs'
>;

/** What to show: the filter plus the time window of queries. */
export interface JournalRequest {
  readonly filter: JournalFilter;
  /** Window of the query in seconds before now; 0 for the whole journal. */
  readonly rangeSeconds: number;
  /** Only entries of the current boot. */
  readonly bootCurrent: boolean;
}

/** Reconnect delay after the given number of consecutive failures (1 = first failure). */
export function followBackoff(failures: number, config: JournalSessionConfig): number {
  const exponent = Math.max(0, failures - 1);
  return Math.min(config.followBackoffInitialMs * 2 ** exponent, config.followBackoffMaxMs);
}

let syntheticIds = 0;

/** Converts a journal entry into a log viewer line; the cursor is its key. */
export function toLogEntry(entry: JournalEntry): LogViewerEntry {
  return {
    id: entry.cursor || `local-${++syntheticIds}`,
    time: toDate(entry.time),
    priority: entry.priority,
    unit: entry.unit || entry.identifier,
    message: entry.message,
  };
}

/**
 * Journal of one server (optionally one unit) for the log view: an initial
 * bounded query, "load older" pages, and a live follow over the
 * `FollowJournal` server stream that reconnects with exponential backoff.
 *
 * Every reconnect asks for `followBacklog` past entries and drops the ones it
 * already holds (keyed by journal cursor), so short interruptions leave no gap.
 * At most `maxLines` entries are kept; the oldest fall out. While paused, new
 * entries wait in a buffer of the same cap and are appended on resume.
 *
 * Errors a retry cannot fix (policy, role, invalid filter, unimplemented) stop
 * the follow with `failed`; `Unauthenticated` stops everything and calls
 * `onUnauthenticated`.
 */
export class JournalSession {
  private readonly entriesState = signal<readonly LogViewerEntry[]>([]);
  private readonly loadingState = signal(false);
  private readonly loadingOlderState = signal(false);
  private readonly errorState = signal<ServicesErrorView | undefined>(undefined);
  private readonly hasOlderState = signal(false);
  private readonly newerTrimmedState = signal(false);
  private readonly cappedState = signal(false);
  private readonly modeState = signal<FollowMode>('off');
  private readonly followErrorState = signal<ServicesErrorView | undefined>(undefined);
  private readonly retryInMsState = signal(0);
  private readonly pausedState = signal(false);
  private readonly pendingState = signal(0);
  private readonly droppedState = signal(0);

  /** Entries, oldest first. */
  readonly entries = this.entriesState.asReadonly();
  /** True while the initial query runs. */
  readonly loading = this.loadingState.asReadonly();
  /** True while an older page is loaded. */
  readonly loadingOlder = this.loadingOlderState.asReadonly();
  /** Error of the last query; `undefined` once a query succeeded. */
  readonly error = this.errorState.asReadonly();
  /** True if older entries exist in the window ("load older" makes sense). */
  readonly hasOlder = this.hasOlderState.asReadonly();
  /** True if loading older entries pushed the newest ones out; reload to see them again. */
  readonly newerTrimmed = this.newerTrimmedState.asReadonly();
  /** True once the cap dropped old entries. */
  readonly capped = this.cappedState.asReadonly();
  /** State of the live follow. */
  readonly mode = this.modeState.asReadonly();
  /** Why the follow stopped or the last reconnect reason. */
  readonly followError = this.followErrorState.asReadonly();
  /** Delay before the next reconnect attempt while `reconnecting`. */
  readonly retryInMs = this.retryInMsState.asReadonly();
  /** True while new entries are held back. */
  readonly paused = this.pausedState.asReadonly();
  /** Number of entries waiting while paused. */
  readonly pending = this.pendingState.asReadonly();
  /** Entries the agent dropped (rate limit, slow client) since the follow started. */
  readonly dropped = this.droppedState.asReadonly();

  private request: JournalRequest | undefined;
  private loadController: AbortController | undefined;
  private followController: AbortController | undefined;
  private olderController: AbortController | undefined;
  private known = new Set<string>();
  private pendingEntries: LogViewerEntry[] = [];
  private wantFollow = false;

  constructor(
    private readonly deps: JournalDeps,
    private readonly config: JournalSessionConfig,
  ) {}

  /**
   * Loads the newest entries for `request` and, with `follow`, starts the
   * live follow afterwards. Cancels everything that ran before.
   */
  async load(request: JournalRequest, follow: boolean): Promise<void> {
    this.stop();
    this.request = request;
    this.wantFollow = follow;
    const controller = new AbortController();
    this.loadController = controller;
    this.pendingEntries = [];
    this.pendingState.set(0);
    this.setEntries([]);
    this.pausedState.set(false);
    this.droppedState.set(0);
    this.cappedState.set(false);
    this.newerTrimmedState.set(false);
    this.hasOlderState.set(false);
    this.errorState.set(undefined);
    this.followErrorState.set(undefined);
    this.loadingState.set(true);
    try {
      const page = await this.deps.query(this.queryParams(request), controller.signal);
      if (controller.signal.aborted) {
        return;
      }
      this.setEntries(this.dedupe(page.entries.map(toLogEntry)));
      this.hasOlderState.set(page.truncated);
    } catch (err) {
      if (controller.signal.aborted) {
        return;
      }
      const view = servicesError(err);
      if (view.kind === 'unauthenticated') {
        this.expire();
        return;
      }
      this.errorState.set(view);
      if (isPermanent(view.kind)) {
        return;
      }
    } finally {
      if (this.loadController === controller) {
        this.loadingState.set(false);
        this.loadController = undefined;
      }
    }
    if (this.wantFollow) {
      this.startFollow();
    }
  }

  /** Loads the page before the oldest entry held. */
  async loadOlder(): Promise<void> {
    const request = this.request;
    const oldest = this.entriesState()[0];
    if (!request || !oldest?.time || this.loadingOlderState()) {
      return;
    }
    const controller = new AbortController();
    this.olderController = controller;
    this.loadingOlderState.set(true);
    try {
      const page = await this.deps.query(
        { ...this.queryParams(request), until: oldest.time },
        controller.signal,
      );
      if (controller.signal.aborted) {
        return;
      }
      const older = this.dedupe(page.entries.map(toLogEntry));
      this.hasOlderState.set(page.truncated);
      let next = [...older, ...this.entriesState()];
      if (next.length > this.config.maxLines) {
        // Keep what the user asked for; the newest entries fall out, so the
        // live follow stops and "jump to the newest" reloads.
        next = next.slice(0, this.config.maxLines);
        this.newerTrimmedState.set(true);
        this.stopFollow();
      }
      this.setEntries(next);
      this.errorState.set(undefined);
    } catch (err) {
      if (controller.signal.aborted) {
        return;
      }
      const view = servicesError(err);
      if (view.kind === 'unauthenticated') {
        this.expire();
        return;
      }
      this.errorState.set(view);
    } finally {
      if (this.olderController === controller) {
        this.loadingOlderState.set(false);
        this.olderController = undefined;
      }
    }
  }

  /** Switches the live follow on or off for the current request. */
  setFollow(on: boolean): void {
    this.wantFollow = on;
    if (!on) {
      this.stopFollow();
      this.resume();
      return;
    }
    if (this.newerTrimmedState() && this.request) {
      void this.load(this.request, true);
      return;
    }
    if (this.request && !this.loadController && !this.followController) {
      this.startFollow();
    }
  }

  /** Holds new entries back until {@link resume}. */
  pause(): void {
    this.pausedState.set(true);
  }

  /** Appends the held-back entries and shows new ones again. */
  resume(): void {
    this.pausedState.set(false);
    const waiting = this.pendingEntries;
    this.pendingEntries = [];
    this.pendingState.set(0);
    if (waiting.length > 0) {
      this.append(waiting);
    }
  }

  /** Stops loading and following; entries stay readable. */
  stop(): void {
    this.loadController?.abort();
    this.loadController = undefined;
    this.olderController?.abort();
    this.olderController = undefined;
    this.loadingState.set(false);
    this.loadingOlderState.set(false);
    this.stopFollow();
  }

  private stopFollow(): void {
    this.followController?.abort();
    this.followController = undefined;
    this.modeState.set('off');
    this.retryInMsState.set(0);
  }

  private startFollow(): void {
    const request = this.request;
    if (!request) {
      return;
    }
    this.stopFollow();
    const controller = new AbortController();
    this.followController = controller;
    this.followErrorState.set(undefined);
    void this.runFollow(request.filter, controller.signal);
  }

  private async runFollow(filter: JournalFilter, signal: AbortSignal): Promise<void> {
    const { deps, config } = this;
    let failures = 0;
    while (!signal.aborted) {
      this.modeState.set(failures === 0 ? 'connecting' : 'reconnecting');
      this.retryInMsState.set(0);
      let healthy = false;
      const markOpen = () => {
        if (!signal.aborted && !healthy) {
          healthy = true;
          this.modeState.set('live');
          this.followErrorState.set(undefined);
        }
      };
      try {
        for await (const msg of deps.follow(filter, config.followBacklog, { signal, onOpen: markOpen })) {
          if (signal.aborted) {
            return;
          }
          markOpen();
          if (msg.dropped > 0n) {
            this.droppedState.update((n) => n + Number(msg.dropped));
          }
          this.receive(msg.entries.map(toLogEntry));
        }
      } catch (err) {
        if (signal.aborted) {
          return;
        }
        const view = servicesError(err);
        if (view.kind === 'unauthenticated') {
          this.expire();
          return;
        }
        this.followErrorState.set(view);
        if (isPermanent(view.kind)) {
          this.followController = undefined;
          this.modeState.set('failed');
          return;
        }
      }
      if (signal.aborted) {
        return;
      }
      failures = healthy ? 1 : failures + 1;
      const delay = followBackoff(failures, config);
      this.modeState.set('reconnecting');
      this.retryInMsState.set(delay);
      await deps.sleep(delay, signal);
    }
  }

  /** New entries from the stream: shown at once, or held back while paused. */
  private receive(entries: readonly LogViewerEntry[]): void {
    const fresh = this.dedupe(entries);
    if (fresh.length === 0) {
      return;
    }
    if (this.pausedState()) {
      let waiting = [...this.pendingEntries, ...fresh];
      if (waiting.length > this.config.maxLines) {
        waiting = waiting.slice(waiting.length - this.config.maxLines);
        this.cappedState.set(true);
      }
      this.pendingEntries = waiting;
      this.pendingState.set(waiting.length);
      return;
    }
    this.append(fresh);
  }

  private append(entries: readonly LogViewerEntry[]): void {
    let next = [...this.entriesState(), ...entries];
    if (next.length > this.config.maxLines) {
      next = next.slice(next.length - this.config.maxLines);
      this.cappedState.set(true);
      this.hasOlderState.set(true);
    }
    this.setEntries(next);
  }

  /** Drops entries already held (shown or waiting) and remembers the new ones. */
  private dedupe(entries: readonly LogViewerEntry[]): LogViewerEntry[] {
    const fresh: LogViewerEntry[] = [];
    for (const entry of entries) {
      const id = entry.id ?? '';
      if (id && this.known.has(id)) {
        continue;
      }
      if (id) {
        this.known.add(id);
      }
      fresh.push(entry);
    }
    return fresh;
  }

  /** Stores the shown entries and rebuilds the key set from them plus the waiting ones. */
  private setEntries(entries: readonly LogViewerEntry[]): void {
    this.entriesState.set(entries);
    this.known = new Set<string>();
    for (const entry of [...entries, ...this.pendingEntries]) {
      if (entry.id) {
        this.known.add(entry.id);
      }
    }
  }

  private queryParams(request: JournalRequest): JournalQueryParams {
    return {
      ...request.filter,
      since:
        request.rangeSeconds > 0 ? new Date(this.deps.now() - request.rangeSeconds * 1000) : undefined,
      limit: this.config.queryLimit,
      bootCurrent: request.bootCurrent,
    };
  }

  private expire(): void {
    this.stop();
    this.deps.onUnauthenticated();
  }
}
