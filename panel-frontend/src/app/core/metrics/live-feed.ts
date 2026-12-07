import { signal } from '@angular/core';
import { Code } from '@connectrpc/connect';
import type { MetricSample } from '../../../gen/zenitdeck/agent/v1/metrics_pb';
import type { WatchLatestResponse } from '../../../gen/zenitdeck/api/v1/metrics_pb';
import { errorCode } from '../api/errors';
import type { MetricsSettings } from '../settings/app-settings';
import { sampleTime } from './sample-view';

/**
 * How the feed currently gets its values:
 * - `connecting`: first stream attempt, nothing received yet
 * - `live`: the WatchLatest stream is open
 * - `reconnecting`: the stream broke, the next attempt waits for its backoff
 * - `polling`: the stream failed repeatedly, GetLatest is polled instead
 * - `stopped`: stopped, or the session expired
 */
export type FeedMode = 'connecting' | 'live' | 'reconnecting' | 'polling' | 'stopped';

/** What the feed needs from the outside; injected so tests can fake time and API. */
export interface FeedDeps {
  watch(
    serverIds: readonly string[],
    options: { signal: AbortSignal; onOpen: () => void },
  ): AsyncIterable<WatchLatestResponse>;
  getLatest(serverIds: readonly string[], signal: AbortSignal): Promise<ReadonlyMap<string, MetricSample>>;
  /** Waits `ms` milliseconds; resolves early when `signal` aborts. */
  sleep(ms: number, signal: AbortSignal): Promise<void>;
  /** Current time in milliseconds. */
  now(): number;
  /** Called once when the panel answers `Unauthenticated`; the feed stops afterwards. */
  onUnauthenticated(): void;
}

/** The part of {@link MetricsSettings} the feed uses. */
export type FeedConfig = Pick<
  MetricsSettings,
  | 'watchBackoffInitialMs'
  | 'watchBackoffMaxMs'
  | 'watchFailuresBeforePolling'
  | 'pollIntervalMs'
  | 'streamRetryMs'
>;

/** Reconnect delay after the given number of consecutive failures (1 = first failure). */
export function backoffDelay(failures: number, config: FeedConfig): number {
  const exponent = Math.max(0, failures - 1);
  return Math.min(config.watchBackoffInitialMs * 2 ** exponent, config.watchBackoffMaxMs);
}

/** Resolves after `ms` or as soon as `signal` aborts. */
export function abortableSleep(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve) => {
    if (signal.aborted) {
      resolve();
      return;
    }
    const timer = setTimeout(done, ms);
    signal.addEventListener('abort', done, { once: true });
    function done(): void {
      clearTimeout(timer);
      signal.removeEventListener('abort', done);
      resolve();
    }
  });
}

/**
 * Live metric values of a set of servers. Prefers the server stream
 * `MetricsService.WatchLatest` and reconnects with exponential backoff when it
 * breaks. After `watchFailuresBeforePolling` failed attempts in a row (or at
 * once when the panel does not implement streaming) it polls `GetLatest`
 * instead and tries the stream again every `streamRetryMs`.
 */
export class LiveFeed {
  private readonly samplesState = signal<ReadonlyMap<string, MetricSample>>(new Map());
  private readonly modeState = signal<FeedMode>('stopped');
  private readonly errorState = signal<unknown>(undefined);
  private controller: AbortController | undefined;

  /** Newest sample per server id. */
  readonly samples = this.samplesState.asReadonly();
  /** Current way of receiving values. */
  readonly mode = this.modeState.asReadonly();
  /** Last error while polling; `undefined` once a call succeeded again. */
  readonly error = this.errorState.asReadonly();

  constructor(
    private readonly deps: FeedDeps,
    private readonly config: FeedConfig,
  ) {}

  /** Starts (or restarts) the feed for `serverIds`; empty means all servers. */
  start(serverIds: readonly string[]): void {
    this.stop();
    const controller = new AbortController();
    this.controller = controller;
    this.samplesState.set(new Map());
    this.errorState.set(undefined);
    void this.run([...serverIds], controller.signal);
  }

  /** Stops the feed; values stay readable. */
  stop(): void {
    this.controller?.abort();
    this.controller = undefined;
    this.modeState.set('stopped');
  }

  private async run(ids: readonly string[], signal: AbortSignal): Promise<void> {
    const { deps, config } = this;
    let failures = 0;
    let nextStreamAttempt = 0;
    this.modeState.set('connecting');

    while (!signal.aborted) {
      const polling = failures >= config.watchFailuresBeforePolling;
      if (!polling || deps.now() >= nextStreamAttempt) {
        let healthy = false;
        const markOpen = () => {
          if (!signal.aborted) {
            healthy = true;
            this.modeState.set('live');
            this.errorState.set(undefined);
          }
        };
        let unimplemented = false;
        try {
          for await (const msg of deps.watch(ids, { signal, onOpen: markOpen })) {
            markOpen();
            if (msg.sample) {
              this.apply([[msg.serverId, msg.sample]]);
            }
          }
        } catch (err) {
          if (signal.aborted) {
            return;
          }
          const code = errorCode(err);
          if (code === Code.Unauthenticated) {
            this.expire();
            return;
          }
          unimplemented = code === Code.Unimplemented;
        }
        if (signal.aborted) {
          return;
        }
        failures = unimplemented ? config.watchFailuresBeforePolling : healthy ? 1 : failures + 1;
        if (failures < config.watchFailuresBeforePolling) {
          // After a healthy stream the values are still fresh; only a failed
          // attempt is worth a warning.
          if (!healthy) {
            this.modeState.set('reconnecting');
          }
          await deps.sleep(backoffDelay(failures, config), signal);
          continue;
        }
        nextStreamAttempt = deps.now() + config.streamRetryMs;
      }

      this.modeState.set('polling');
      try {
        const latest = await deps.getLatest(ids, signal);
        this.apply(latest.entries());
        this.errorState.set(undefined);
      } catch (err) {
        if (signal.aborted) {
          return;
        }
        if (errorCode(err) === Code.Unauthenticated) {
          this.expire();
          return;
        }
        this.errorState.set(err);
      }
      const untilRetry = Math.max(0, nextStreamAttempt - deps.now());
      await deps.sleep(Math.min(config.pollIntervalMs, untilRetry), signal);
    }
  }

  /** Stores samples that are newer than what the feed already has. */
  private apply(entries: Iterable<readonly [string, MetricSample]>): void {
    let next: Map<string, MetricSample> | undefined;
    const current = this.samplesState();
    for (const [id, sample] of entries) {
      const known = (next ?? current).get(id);
      if (known && sampleTime(known) >= sampleTime(sample)) {
        continue;
      }
      next ??= new Map(current);
      next.set(id, sample);
    }
    if (next) {
      this.samplesState.set(next);
    }
  }

  private expire(): void {
    this.modeState.set('stopped');
    this.deps.onUnauthenticated();
  }
}
