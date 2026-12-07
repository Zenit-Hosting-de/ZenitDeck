import { computed, signal } from '@angular/core';
import type { Rollout, WatchRolloutResponse } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { apiError, type ApiErrorKind, type ApiErrorView } from './api-errors';
import { isFinalRollout } from './rollout-view';
import type { RolloutWatchSettings } from './rollouts-settings';

/**
 * State of the watch:
 * - `idle`: nothing watched
 * - `connecting`: rollout or stream requested, no answer yet
 * - `live`: the WatchRollout stream is open
 * - `reconnecting`: the stream broke, the next attempt waits for its backoff
 * - `polling`: the panel cannot stream; GetRollout is polled instead
 * - `done`: the rollout reached a final state
 * - `failed`: stopped by an error a retry cannot fix (see `error`)
 */
export type RolloutWatchMode =
  'idle' | 'connecting' | 'live' | 'reconnecting' | 'polling' | 'done' | 'failed';

/** What the watch needs from the outside; injected so tests can fake time and API. */
export interface RolloutWatchDeps {
  getRollout(id: string, signal: AbortSignal): Promise<Rollout>;
  watch(
    id: string,
    options: { signal: AbortSignal; onOpen: () => void },
  ): AsyncIterable<WatchRolloutResponse>;
  /** Waits `ms` milliseconds; resolves early when `signal` aborts. */
  sleep(ms: number, signal: AbortSignal): Promise<void>;
  /** Called once when the panel answers `Unauthenticated`; the watch stops afterwards. */
  onUnauthenticated(): void;
}

/** Reconnect delay after the given number of consecutive failures (1 = first failure). */
export function rolloutBackoff(failures: number, config: RolloutWatchSettings): number {
  const exponent = Math.max(0, failures - 1);
  return Math.min(config.backoffInitialMs * 2 ** exponent, config.backoffMaxMs);
}

/** Error kinds a reconnect cannot fix. */
const PERMANENT: ReadonlySet<ApiErrorKind> = new Set<ApiErrorKind>([
  'forbidden',
  'invalid',
  'notFound',
  'precondition',
]);

/**
 * Live state of one rollout for the detail page: loads it with GetRollout,
 * then follows WatchRollout, which sends the full rollout on every change
 * until a final state. A broken stream reconnects with exponential backoff
 * (every message is a full snapshot, so nothing is lost); without streaming
 * support GetRollout is polled.
 */
export class RolloutWatch {
  private readonly rolloutState = signal<Rollout | undefined>(undefined);
  private readonly modeState = signal<RolloutWatchMode>('idle');
  private readonly errorState = signal<ApiErrorView | undefined>(undefined);
  private readonly retryInMsState = signal(0);

  /** The rollout as last received. */
  readonly rollout = this.rolloutState.asReadonly();
  readonly mode = this.modeState.asReadonly();
  /** Last error of loading or streaming. */
  readonly error = this.errorState.asReadonly();
  /** Delay of the pending reconnect in milliseconds, 0 if none. */
  readonly retryInMs = this.retryInMsState.asReadonly();
  /** True once the rollout reached a final state. */
  readonly finished = computed(() => {
    const r = this.rolloutState();
    return r !== undefined && isFinalRollout(r.status);
  });

  private controller: AbortController | undefined;
  private id = '';

  constructor(
    private readonly deps: RolloutWatchDeps,
    private readonly config: RolloutWatchSettings,
  ) {}

  /** Starts watching `id`; a running watch stops first. */
  start(id: string): void {
    this.stop();
    this.id = id;
    this.rolloutState.set(undefined);
    this.errorState.set(undefined);
    const controller = new AbortController();
    this.controller = controller;
    void this.run(controller.signal);
  }

  /** Stops loading and streaming; the state stays as it is. */
  stop(): void {
    this.controller?.abort();
    this.controller = undefined;
    this.retryInMsState.set(0);
    if (!['done', 'failed'].includes(this.modeState())) {
      this.modeState.set('idle');
    }
  }

  /** Takes over a rollout changed elsewhere (the answer of pause, resume or abort). */
  apply(rollout: Rollout): void {
    if (rollout.id !== this.id) {
      return;
    }
    const current = this.rolloutState();
    // Answers of pause/resume/abort may come without batches; keep the known ones.
    this.rolloutState.set(
      rollout.batches.length === 0 && current ? { ...rollout, batches: current.batches } : rollout,
    );
  }

  private async run(signal: AbortSignal): Promise<void> {
    this.modeState.set('connecting');
    if (!(await this.load(signal))) {
      return;
    }
    if (this.finished()) {
      this.finish();
      return;
    }
    let failures = 0;
    while (!signal.aborted) {
      this.modeState.set(failures === 0 ? 'connecting' : 'reconnecting');
      this.retryInMsState.set(0);
      let healthy = false;
      const markOpen = () => {
        if (!signal.aborted && !healthy) {
          healthy = true;
          this.modeState.set('live');
          this.errorState.set(undefined);
        }
      };
      try {
        for await (const res of this.deps.watch(this.id, { signal, onOpen: markOpen })) {
          if (signal.aborted) {
            return;
          }
          markOpen();
          if (res.rollout) {
            this.apply(res.rollout);
          }
        }
        if (signal.aborted) {
          return;
        }
        if (this.finished()) {
          this.finish();
          return;
        }
      } catch (err) {
        if (signal.aborted) {
          return;
        }
        const view = apiError(err);
        if (view.kind === 'unauthenticated') {
          this.expire();
          return;
        }
        if (view.kind === 'unsupported') {
          await this.poll(signal);
          return;
        }
        this.errorState.set(view);
        if (PERMANENT.has(view.kind)) {
          this.modeState.set('failed');
          return;
        }
      }
      failures = healthy ? 1 : failures + 1;
      const delay = rolloutBackoff(failures, this.config);
      this.modeState.set('reconnecting');
      this.retryInMsState.set(delay);
      await this.deps.sleep(delay, signal);
    }
  }

  /** Polls GetRollout until it is final (fallback without streaming). */
  private async poll(signal: AbortSignal): Promise<void> {
    while (!signal.aborted) {
      this.modeState.set('polling');
      await this.deps.sleep(this.config.pollMs, signal);
      if (signal.aborted || !(await this.load(signal))) {
        return;
      }
      if (this.finished()) {
        this.finish();
        return;
      }
    }
  }

  /** Loads the rollout; false if the watch has to stop. */
  private async load(signal: AbortSignal): Promise<boolean> {
    try {
      const rollout = await this.deps.getRollout(this.id, signal);
      if (signal.aborted) {
        return false;
      }
      this.apply(rollout);
      return true;
    } catch (err) {
      if (signal.aborted) {
        return false;
      }
      const view = apiError(err);
      if (view.kind === 'unauthenticated') {
        this.expire();
        return false;
      }
      this.errorState.set(view);
      if (PERMANENT.has(view.kind)) {
        this.modeState.set('failed');
        return false;
      }
      // A transient failure of the first load: streaming may still work.
      return true;
    }
  }

  private finish(): void {
    this.controller = undefined;
    this.retryInMsState.set(0);
    this.errorState.set(undefined);
    this.modeState.set('done');
  }

  private expire(): void {
    this.controller?.abort();
    this.controller = undefined;
    this.modeState.set('failed');
    this.deps.onUnauthenticated();
  }
}
