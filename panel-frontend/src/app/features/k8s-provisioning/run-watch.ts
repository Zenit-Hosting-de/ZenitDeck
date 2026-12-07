import { computed, signal } from '@angular/core';
import type { ProvRun } from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { isFinalRun } from './plan-model';
import { provisioningError, type ProvisioningErrorView } from './provisioning-errors';

/** What the watch needs from the outside; injected so tests can fake time and API. */
export interface RunWatchDeps {
  getRun(runId: string, signal: AbortSignal): Promise<ProvRun>;
  /** Waits `ms` milliseconds; resolves early when `signal` aborts. */
  sleep(ms: number, signal: AbortSignal): Promise<void>;
  /** Called once when the panel answers `Unauthenticated`; the watch stops afterwards. */
  onUnauthenticated(): void;
}

/** Error kinds polling again cannot fix. */
const PERMANENT = new Set(['forbidden', 'notFound', 'invalid', 'unsupported']);

/**
 * Follows a provisioning run: loads it with GetProvisioningRun every
 * `pollMs` until it reached a final state (succeeded, failed, canceled,
 * expired). Transient errors are kept in `error` and polling goes on;
 * permanent ones stop the watch. The detailed log of the job comes from the
 * job view (WatchJob of the job engine), this watch carries the step state.
 */
export class RunWatch {
  private readonly runState = signal<ProvRun | undefined>(undefined);
  private readonly errorState = signal<ProvisioningErrorView | undefined>(undefined);
  private readonly loadingState = signal(false);
  private readonly stoppedState = signal(false);

  /** The run as last loaded. */
  readonly run = this.runState.asReadonly();
  readonly error = this.errorState.asReadonly();
  /** True until the first answer arrived. */
  readonly loading = this.loadingState.asReadonly();
  /** True when the watch gave up after a permanent error. */
  readonly stopped = this.stoppedState.asReadonly();
  /** True once the run reached a final state. */
  readonly finished = computed(() => {
    const r = this.runState();
    return r !== undefined && isFinalRun(r.status);
  });

  private controller: AbortController | undefined;

  constructor(
    private readonly deps: RunWatchDeps,
    private readonly pollMs: number,
  ) {}

  /** Starts watching; `initial` (e.g. the answer of the confirm call) is shown right away. */
  start(runId: string, initial?: ProvRun): void {
    this.stop();
    this.runState.set(initial);
    this.errorState.set(undefined);
    this.stoppedState.set(false);
    this.loadingState.set(initial === undefined);
    const controller = new AbortController();
    this.controller = controller;
    void this.loop(runId, controller.signal);
  }

  /** Stops polling; the state stays. */
  stop(): void {
    this.controller?.abort();
    this.controller = undefined;
  }

  private async loop(runId: string, signal: AbortSignal): Promise<void> {
    while (!signal.aborted) {
      try {
        const run = await this.deps.getRun(runId, signal);
        if (signal.aborted) {
          return;
        }
        this.runState.set(run);
        this.errorState.set(undefined);
        if (isFinalRun(run.status)) {
          this.loadingState.set(false);
          this.controller = undefined;
          return;
        }
      } catch (err) {
        if (signal.aborted) {
          return;
        }
        const view = provisioningError(err);
        if (view.kind === 'unauthenticated') {
          this.stop();
          this.deps.onUnauthenticated();
          return;
        }
        this.errorState.set(view);
        if (PERMANENT.has(view.kind)) {
          this.loadingState.set(false);
          this.stoppedState.set(true);
          this.controller = undefined;
          return;
        }
      }
      this.loadingState.set(false);
      await this.deps.sleep(Math.max(250, this.pollMs), signal);
    }
  }
}
