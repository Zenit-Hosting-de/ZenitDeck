import { Injectable, inject } from '@angular/core';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { createClient } from '@connectrpc/connect';
import {
  UpdateService,
  type InstallMode,
  type Job,
  type JobEvent,
  type JobState,
  type RebootPolicy,
  type ServerUpdates,
  type UpdateAgentsResponse,
} from '../../../gen/zenitdeck/api/v1/updates_pb';
import type { Labels } from '../../core/api/server-api';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** Parameters of {@link UpdatesApi.installUpdates}. */
export interface InstallParams {
  readonly serverId: string;
  readonly mode: InstallMode;
  /** Package names, only for `InstallMode.NAMES`. */
  readonly names: readonly string[];
  readonly autoremove: boolean;
  readonly rebootPolicy: RebootPolicy;
  /** Start time; `undefined` starts right away. */
  readonly scheduleAt?: Date;
}

/** Filter of {@link UpdatesApi.listJobs}. */
export interface JobFilter {
  readonly serverId?: string;
  readonly kind?: string;
  readonly states?: readonly JobState[];
  readonly pageSize?: number;
  readonly pageToken?: string;
}

/** Options of {@link UpdatesApi.watchJob}. */
export interface WatchOptions {
  readonly signal?: AbortSignal;
  /** Called once the panel answered with response headers, i.e. the stream is open. */
  readonly onOpen?: () => void;
}

/** Typed access to `zenitdeck.api.v1.UpdateService` (updates and the job engine). */
@Injectable({ providedIn: 'root' })
export class UpdatesApi {
  private readonly client = createClient(UpdateService, inject(CONNECT_TRANSPORT));

  /** Cached update state per server. Without ids and labels all servers are returned. */
  async listUpdates(
    filter: { serverIds?: readonly string[]; labels?: Labels; summaryOnly?: boolean } = {},
    signal?: AbortSignal,
  ): Promise<ServerUpdates[]> {
    const res = await this.client.listUpdates(
      {
        serverIds: [...(filter.serverIds ?? [])],
        labels: { ...(filter.labels ?? {}) },
        summaryOnly: filter.summaryOnly ?? false,
      },
      { signal },
    );
    return res.servers;
  }

  /** Update state of one server; `undefined` if the panel knows none. */
  async getServerUpdates(
    serverId: string,
    signal?: AbortSignal,
  ): Promise<ServerUpdates | undefined> {
    const servers = await this.listUpdates({ serverIds: [serverId] }, signal);
    return servers.find((s) => s.serverId === serverId);
  }

  /** Enqueues a refresh of the package lists; returns the job id. */
  async refreshUpdates(serverId: string): Promise<string> {
    return (await this.client.refreshUpdates({ serverId })).jobId;
  }

  /** Enqueues an installation, now or at `scheduleAt`; returns the job id. */
  async installUpdates(params: InstallParams): Promise<string> {
    const res = await this.client.installUpdates({
      serverId: params.serverId,
      mode: params.mode,
      names: [...params.names],
      autoremove: params.autoremove,
      rebootPolicy: params.rebootPolicy,
      scheduleAt: params.scheduleAt ? timestampFromDate(params.scheduleAt) : undefined,
    });
    return res.jobId;
  }

  /** Enqueues a reboot. `confirmName` must equal the server name; returns the job id. */
  async rebootServer(serverId: string, confirmName: string, delaySeconds = 0): Promise<string> {
    return (await this.client.rebootServer({ serverId, confirmName, delaySeconds })).jobId;
  }

  /**
   * Enqueues one agent self-update job per server ("updates.agent").
   * `version` empty means the newest release of the panel; a downgrade needs
   * `allowDowngrade` and a fresh second factor (wrap in StepUp.run).
   */
  async updateAgents(
    serverIds: readonly string[],
    version: string,
    allowDowngrade: boolean,
  ): Promise<UpdateAgentsResponse> {
    return this.client.updateAgents({ serverIds: [...serverIds], version, allowDowngrade });
  }

  /** Jobs, newest first. */
  async listJobs(
    filter: JobFilter = {},
    signal?: AbortSignal,
  ): Promise<{ jobs: Job[]; nextPageToken: string }> {
    const res = await this.client.listJobs(
      {
        serverId: filter.serverId ?? '',
        kind: filter.kind ?? '',
        states: [...(filter.states ?? [])],
        pageSize: filter.pageSize ?? 0,
        pageToken: filter.pageToken ?? '',
      },
      { signal },
    );
    return { jobs: res.jobs, nextPageToken: res.nextPageToken };
  }

  /** One job. */
  async getJob(jobId: string, signal?: AbortSignal): Promise<Job> {
    const res = await this.client.getJob({ jobId }, { signal });
    if (!res.job) {
      throw new Error(`GetJob returned no job for ${jobId}`);
    }
    return res.job;
  }

  /** Cancels a queued or running job and returns it afterwards. */
  async cancelJob(jobId: string): Promise<Job | undefined> {
    return (await this.client.cancelJob({ jobId })).job;
  }

  /**
   * Streams the events of a job: stored events after `afterSeq` first, then
   * live ones. Ends after the job reached a final state.
   */
  watchJob(jobId: string, afterSeq: bigint, options: WatchOptions = {}): AsyncIterable<JobEvent> {
    return this.client.watchJob(
      { jobId, afterSeq },
      { signal: options.signal, onHeader: () => options.onOpen?.() },
    );
  }
}
