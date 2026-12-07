import { DestroyRef, inject, signal } from '@angular/core';
import { Code } from '@connectrpc/connect';
import type {
  K8sClusterHealth,
  WatchK8sClusterHealthResponse,
} from '../../../gen/zenitdeck/api/v1/k8smonitoring_pb';
import { errorCode } from '../../core/api/errors';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { abortableSleep } from '../../core/metrics/live-feed';
import { K8sMonitoringApi } from './k8s-monitoring-api';
import { K8S_MONITORING_SETTINGS, type K8sMonitoringSettings } from './k8s-monitoring-settings';

/**
 * How the watch currently gets the health:
 * - `connecting`: first stream attempt, nothing received yet
 * - `live`: the WatchClusterHealth stream is open
 * - `reconnecting`: the stream broke, the next attempt waits for its backoff
 * - `polling`: the stream failed repeatedly, GetClusterHealth is polled instead
 * - `stopped`: stopped, or the session expired / access was refused
 */
export type HealthWatchMode = 'connecting' | 'live' | 'reconnecting' | 'polling' | 'stopped';

/** What the watch needs from the outside; injected so tests can fake time and API. */
export interface HealthWatchDeps {
  watch(
    clusterId: string,
    options: { signal: AbortSignal; onOpen: () => void },
  ): AsyncIterable<WatchK8sClusterHealthResponse>;
  get(clusterId: string, signal: AbortSignal): Promise<K8sClusterHealth>;
  sleep(ms: number, signal: AbortSignal): Promise<void>;
  now(): number;
  onUnauthenticated(): void;
}

/** The part of {@link K8sMonitoringSettings} the watch uses. */
export type HealthWatchConfig = Pick<
  K8sMonitoringSettings,
  | 'watchBackoffInitialMs'
  | 'watchBackoffMaxMs'
  | 'watchFailuresBeforePolling'
  | 'pollIntervalMs'
  | 'streamRetryMs'
>;

/** Reconnect delay after the given number of consecutive failures (1 = first failure). */
export function healthBackoff(failures: number, config: HealthWatchConfig): number {
  const exponent = Math.max(0, failures - 1);
  return Math.min(config.watchBackoffInitialMs * 2 ** exponent, config.watchBackoffMaxMs);
}

/** Errors a retry cannot fix: the watch stops and shows them. */
const PERMANENT = new Set<Code>([Code.PermissionDenied, Code.NotFound, Code.InvalidArgument]);

/**
 * Live health of one Kubernetes cluster. Prefers the server stream
 * `K8sMonitoringService.WatchClusterHealth` (current health, then every
 * new collection) and reconnects with exponential backoff. After
 * `watchFailuresBeforePolling` failed attempts in a row (or at once when the
 * panel does not implement streaming) it polls `GetClusterHealth` and tries
 * the stream again every `streamRetryMs`.
 */
export class HealthWatch {
  private readonly healthState = signal<K8sClusterHealth | undefined>(undefined);
  private readonly modeState = signal<HealthWatchMode>('stopped');
  private readonly errorState = signal<unknown>(undefined);
  private readonly retryState = signal(0);
  private controller: AbortController | undefined;

  /** Newest health. */
  readonly health = this.healthState.asReadonly();
  readonly mode = this.modeState.asReadonly();
  /** Last error; undefined once a call succeeded again. */
  readonly error = this.errorState.asReadonly();
  /** Delay of the pending reconnect in milliseconds (0: none). */
  readonly retryInMs = this.retryState.asReadonly();

  constructor(
    private readonly deps: HealthWatchDeps,
    private readonly config: HealthWatchConfig,
  ) {}

  /** Starts (or restarts) the watch of `clusterId`. */
  start(clusterId: string): void {
    this.stop();
    const controller = new AbortController();
    this.controller = controller;
    this.healthState.set(undefined);
    this.errorState.set(undefined);
    void this.run(clusterId, controller.signal);
  }

  stop(): void {
    this.controller?.abort();
    this.controller = undefined;
    this.modeState.set('stopped');
    this.retryState.set(0);
  }

  private async run(clusterId: string, signal: AbortSignal): Promise<void> {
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
            this.retryState.set(0);
          }
        };
        let unimplemented = false;
        try {
          for await (const msg of deps.watch(clusterId, { signal, onOpen: markOpen })) {
            markOpen();
            if (msg.health) {
              this.healthState.set(msg.health);
              this.errorState.set(undefined);
            }
          }
        } catch (err) {
          if (signal.aborted) {
            return;
          }
          if (this.handleFatal(err)) {
            return;
          }
          unimplemented = errorCode(err) === Code.Unimplemented;
          this.errorState.set(err);
        }
        if (signal.aborted) {
          return;
        }
        failures = unimplemented ? config.watchFailuresBeforePolling : healthy ? 1 : failures + 1;
        if (failures < config.watchFailuresBeforePolling) {
          const delay = healthBackoff(failures, config);
          this.modeState.set('reconnecting');
          this.retryState.set(delay);
          await deps.sleep(delay, signal);
          this.retryState.set(0);
          continue;
        }
        nextStreamAttempt = deps.now() + config.streamRetryMs;
      }

      this.modeState.set('polling');
      try {
        this.healthState.set(await deps.get(clusterId, signal));
        this.errorState.set(undefined);
      } catch (err) {
        if (signal.aborted) {
          return;
        }
        if (this.handleFatal(err)) {
          return;
        }
        this.errorState.set(err);
      }
      const untilRetry = Math.max(0, nextStreamAttempt - deps.now());
      await deps.sleep(Math.min(config.pollIntervalMs, untilRetry), signal);
    }
  }

  /** Stops on errors a retry cannot fix; true when stopped. */
  private handleFatal(err: unknown): boolean {
    const code = errorCode(err);
    if (code === Code.Unauthenticated) {
      this.modeState.set('stopped');
      this.deps.onUnauthenticated();
      return true;
    }
    if (PERMANENT.has(code)) {
      this.errorState.set(err);
      this.modeState.set('stopped');
      return true;
    }
    return false;
  }
}

/**
 * Creates a {@link HealthWatch} wired to the panel API. Must run in an
 * injection context; the watch stops when that context is destroyed.
 */
export function injectHealthWatch(): HealthWatch {
  const api = inject(K8sMonitoringApi);
  const redirect = inject(AuthRedirect);
  const watch = new HealthWatch(
    {
      watch: (id, options) => api.watchHealth(id, options),
      get: (id, signal) => api.getHealth(id, signal),
      sleep: abortableSleep,
      now: () => Date.now(),
      onUnauthenticated: () => redirect.sessionExpired(),
    },
    inject(K8S_MONITORING_SETTINGS),
  );
  inject(DestroyRef).onDestroy(() => watch.stop());
  return watch;
}
