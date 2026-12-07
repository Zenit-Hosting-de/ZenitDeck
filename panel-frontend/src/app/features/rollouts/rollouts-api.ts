import { Injectable, inject } from '@angular/core';
import { createClient } from '@connectrpc/connect';
import {
  RolloutService,
  type Rollout,
  type RolloutStatus,
  type StartRolloutRequest,
  type WatchRolloutResponse,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** Filter of {@link RolloutsApi.listRollouts}. */
export interface RolloutFilter {
  readonly clusterId?: string;
  readonly statuses?: readonly RolloutStatus[];
  readonly pageSize?: number;
  readonly pageToken?: string;
}

/** Options of {@link RolloutsApi.watchRollout}. */
export interface RolloutWatchOptions {
  readonly signal?: AbortSignal;
  /** Called once the panel answered with response headers, i.e. the stream is open. */
  readonly onOpen?: () => void;
}

/** Typed access to `zenitdeck.api.v1.RolloutService` (staged rollouts). */
@Injectable({ providedIn: 'root' })
export class RolloutsApi {
  private readonly client = createClient(RolloutService, inject(CONNECT_TRANSPORT));

  /**
   * Starts a staged rollout, or with `dryRun` only returns its plan (batches,
   * skipped servers) without storing anything. Rollouts that may reboot
   * servers need the admin role and a fresh second factor (wrap the call in
   * `StepUp.run`).
   */
  async startRollout(request: StartRolloutRequest): Promise<Rollout> {
    const res = await this.client.startRollout(request);
    return required(res.rollout, request.name || 'new rollout');
  }

  /** Rollouts, newest first. */
  async listRollouts(
    filter: RolloutFilter = {},
    signal?: AbortSignal,
  ): Promise<{ rollouts: Rollout[]; nextPageToken: string }> {
    const res = await this.client.listRollouts(
      {
        clusterId: filter.clusterId ?? '',
        statuses: [...(filter.statuses ?? [])],
        pageSize: filter.pageSize ?? 0,
        pageToken: filter.pageToken ?? '',
      },
      { signal },
    );
    return { rollouts: res.rollouts, nextPageToken: res.nextPageToken };
  }

  /** One rollout with its batches. */
  async getRollout(rolloutId: string, signal?: AbortSignal): Promise<Rollout> {
    return required((await this.client.getRollout({ rolloutId }, { signal })).rollout, rolloutId);
  }

  /** Lets the running batch finish and starts no further one. */
  async pauseRollout(rolloutId: string): Promise<Rollout> {
    return required((await this.client.pauseRollout({ rolloutId })).rollout, rolloutId);
  }

  /** Continues a paused rollout, optionally running failed steps again. */
  async resumeRollout(rolloutId: string, retryFailed: boolean): Promise<Rollout> {
    return required(
      (await this.client.resumeRollout({ rolloutId, retryFailed })).rollout,
      rolloutId,
    );
  }

  /** Stops the rollout; open steps become aborted. */
  async abortRollout(rolloutId: string): Promise<Rollout> {
    return required((await this.client.abortRollout({ rolloutId })).rollout, rolloutId);
  }

  /** Current state, then every change until the rollout reached a final state. */
  watchRollout(
    rolloutId: string,
    options: RolloutWatchOptions = {},
  ): AsyncIterable<WatchRolloutResponse> {
    return this.client.watchRollout(
      { rolloutId },
      { signal: options.signal, onHeader: () => options.onOpen?.() },
    );
  }
}

function required(rollout: Rollout | undefined, id: string): Rollout {
  if (!rollout) {
    throw new Error(`RolloutService returned no rollout for ${id}`);
  }
  return rollout;
}
