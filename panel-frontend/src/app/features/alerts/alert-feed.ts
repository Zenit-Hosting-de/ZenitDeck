import { computed, signal } from '@angular/core';
import { Code } from '@connectrpc/connect';
import { AlertState, type Alert, type AlertEvent } from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { errorCode } from '../../core/api/errors';
import { backoffDelay } from '../../core/metrics/live-feed';
import {
  EMPTY_LISTS,
  applyEvent,
  criticalCount,
  listsFromSnapshot,
  upsertAlert,
  type AlertLists,
} from './alert-model';
import type { AlertsSettings } from './alerts-settings';

/**
 * How the feed currently gets its alerts:
 * - `connecting`: first attempt, nothing received yet
 * - `live`: the WatchAlerts stream is open
 * - `reconnecting`: the stream broke, the next attempt waits for its backoff
 * - `polling`: the stream failed repeatedly, ListAlerts is polled instead
 * - `stopped`: stopped, or the session expired
 */
export type AlertFeedMode = 'connecting' | 'live' | 'reconnecting' | 'polling' | 'stopped';

/** What the feed needs from the outside; injected so tests can fake time and API. */
export interface AlertFeedDeps {
  listAlerts(states: readonly AlertState[], limit: number, signal: AbortSignal): Promise<Alert[]>;
  watch(options: { signal: AbortSignal; onOpen: () => void }): AsyncIterable<AlertEvent>;
  /** Waits `ms` milliseconds; resolves early when `signal` aborts. */
  sleep(ms: number, signal: AbortSignal): Promise<void>;
  /** Current time in milliseconds. */
  now(): number;
  /** Called once when the panel answers `Unauthenticated`; the feed stops afterwards. */
  onUnauthenticated(): void;
}

/** The part of {@link AlertsSettings} the feed uses. */
export type AlertFeedConfig = Pick<
  AlertsSettings,
  | 'watchBackoffInitialMs'
  | 'watchBackoffMaxMs'
  | 'watchFailuresBeforePolling'
  | 'pollIntervalMs'
  | 'streamRetryMs'
  | 'openLimit'
  | 'resolvedLimit'
>;

/**
 * Firing and recently resolved alerts, kept current. Opens the server stream
 * `AlertService.WatchAlerts`; once it is open, ListAlerts loads a snapshot
 * (the stream replays nothing) and events that arrived meanwhile are applied
 * on top. A broken stream reconnects with exponential backoff and reloads the
 * snapshot. After `watchFailuresBeforePolling` failures in a row (or at once
 * when the panel does not implement streaming) ListAlerts is polled every
 * `pollIntervalMs` and the stream is retried every `streamRetryMs`.
 */
export class AlertFeed {
  private readonly listsState = signal<AlertLists>(EMPTY_LISTS);
  private readonly modeState = signal<AlertFeedMode>('stopped');
  private readonly errorState = signal<unknown>(undefined);
  private readonly loadedState = signal(false);
  private readonly retryAtState = signal<number | undefined>(undefined);
  private controller: AbortController | undefined;

  /** Firing and resolved alerts. */
  readonly lists = this.listsState.asReadonly();
  /** Current way of receiving alerts. */
  readonly mode = this.modeState.asReadonly();
  /** Last error of a snapshot load; `undefined` once a load succeeded again. */
  readonly error = this.errorState.asReadonly();
  /** True once a snapshot has been loaded. */
  readonly loaded = this.loadedState.asReadonly();
  /** While reconnecting: time (ms) of the next stream attempt. */
  readonly retryAt = this.retryAtState.asReadonly();
  /** Number of firing critical alerts. */
  readonly critical = computed(() => criticalCount(this.listsState().open));

  constructor(
    private readonly deps: AlertFeedDeps,
    private readonly config: AlertFeedConfig,
  ) {}

  /** True while the feed runs. */
  get running(): boolean {
    return this.controller !== undefined;
  }

  /** Starts (or restarts) the feed. */
  start(): void {
    this.stop();
    const controller = new AbortController();
    this.controller = controller;
    this.errorState.set(undefined);
    void this.run(controller.signal);
  }

  /** Stops the feed; the lists stay readable. */
  stop(): void {
    this.controller?.abort();
    this.controller = undefined;
    this.modeState.set('stopped');
    this.retryAtState.set(undefined);
  }

  /** Takes over an alert an API call returned (e.g. after acknowledging). */
  upsert(alert: Alert): void {
    this.listsState.update((lists) => upsertAlert(lists, alert, this.config.resolvedLimit));
  }

  /** Loads a fresh snapshot now (e.g. after a rule was deleted). */
  async reload(): Promise<void> {
    const signal = this.controller?.signal ?? new AbortController().signal;
    await this.loadSnapshot(signal);
  }

  /** Loads open and resolved alerts; returns false on error (stored in `error`). */
  private async loadSnapshot(signal: AbortSignal): Promise<boolean> {
    try {
      const [open, resolved] = await Promise.all([
        this.deps.listAlerts([AlertState.FIRING], this.config.openLimit, signal),
        this.deps.listAlerts([AlertState.RESOLVED], this.config.resolvedLimit, signal),
      ]);
      if (signal.aborted) {
        return false;
      }
      this.listsState.set(listsFromSnapshot(open, resolved, this.config.resolvedLimit));
      this.loadedState.set(true);
      this.errorState.set(undefined);
      return true;
    } catch (err) {
      if (signal.aborted) {
        return false;
      }
      if (errorCode(err) === Code.Unauthenticated) {
        this.expire();
        return false;
      }
      this.errorState.set(err);
      return false;
    }
  }

  private async run(signal: AbortSignal): Promise<void> {
    const { deps, config } = this;
    let failures = 0;
    let nextStreamAttempt = 0;
    this.modeState.set('connecting');

    while (!signal.aborted) {
      const polling = failures >= config.watchFailuresBeforePolling;
      if (!polling || deps.now() >= nextStreamAttempt) {
        const outcome = await this.stream(signal);
        if (signal.aborted || outcome === 'expired') {
          return;
        }
        failures =
          outcome === 'unimplemented'
            ? config.watchFailuresBeforePolling
            : outcome === 'healthy'
              ? 1
              : failures + 1;
        if (failures < config.watchFailuresBeforePolling) {
          const delay = backoffDelay(failures, config);
          // After a healthy stream the lists are still current; only a
          // failed attempt is worth a warning.
          if (outcome !== 'healthy') {
            this.modeState.set('reconnecting');
            this.retryAtState.set(deps.now() + delay);
          }
          await deps.sleep(delay, signal);
          this.retryAtState.set(undefined);
          continue;
        }
        nextStreamAttempt = deps.now() + config.streamRetryMs;
      }

      this.modeState.set('polling');
      await this.loadSnapshot(signal);
      if (signal.aborted) {
        return;
      }
      const untilRetry = Math.max(0, nextStreamAttempt - deps.now());
      await deps.sleep(Math.min(config.pollIntervalMs, untilRetry), signal);
    }
  }

  /**
   * One stream attempt. Events that arrive before the snapshot is loaded are
   * queued and applied after it.
   */
  private async stream(
    signal: AbortSignal,
  ): Promise<'healthy' | 'failed' | 'unimplemented' | 'expired'> {
    let opened = false;
    let snapshot: Promise<boolean> | undefined;
    let snapshotDone = false;
    const queue: AlertEvent[] = [];

    const markOpen = () => {
      if (opened || signal.aborted) {
        return;
      }
      opened = true;
      this.modeState.set('live');
      snapshot = this.loadSnapshot(signal).then((ok) => {
        snapshotDone = true;
        this.applyAll(queue.splice(0));
        return ok;
      });
    };

    try {
      for await (const event of this.deps.watch({ signal, onOpen: markOpen })) {
        markOpen();
        if (snapshotDone) {
          this.applyAll([event]);
        } else {
          queue.push(event);
        }
      }
    } catch (err) {
      if (signal.aborted) {
        return 'failed';
      }
      const code = errorCode(err);
      if (code === Code.Unauthenticated) {
        this.expire();
        return 'expired';
      }
      if (snapshot) {
        await snapshot;
      }
      if (code === Code.Unimplemented) {
        return 'unimplemented';
      }
      return opened ? 'healthy' : 'failed';
    }
    if (snapshot) {
      await snapshot;
    }
    return opened ? 'healthy' : 'failed';
  }

  private applyAll(events: readonly AlertEvent[]): void {
    if (events.length === 0) {
      return;
    }
    let lists = this.listsState();
    for (const event of events) {
      lists = applyEvent(lists, event, this.config.resolvedLimit);
    }
    this.listsState.set(lists);
  }

  private expire(): void {
    this.controller?.abort();
    this.controller = undefined;
    this.modeState.set('stopped');
    this.retryAtState.set(undefined);
    this.deps.onUnauthenticated();
  }
}
