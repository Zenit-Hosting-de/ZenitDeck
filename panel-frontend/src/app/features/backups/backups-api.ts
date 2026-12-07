import { Injectable, inject } from '@angular/core';
import type { MessageInitShape } from '@bufbuild/protobuf';
import { createClient } from '@connectrpc/connect';
import {
  BackupService,
  VeleroService,
  type BackupJob,
  type BackupJobSpecSchema,
  type BackupRun,
  type BackupRunKind,
  type BackupTarget,
  type ListBackupSnapshotsResponse,
  type ListVeleroBackupsResponse,
  type ListVeleroSchedulesResponse,
  type RestoreBackupRequestSchema,
  type CreateVeleroBackupRequestSchema,
  type VeleroBackup,
  type VeleroRestore,
  type VeleroRestoreRequestSchema,
} from '../../../gen/zenitdeck/api/v1/backups_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** Fields of a target; empty credentials on update keep the stored ones. */
export interface TargetInput {
  readonly name: string;
  readonly endpoint: string;
  readonly bucket: string;
  readonly prefix: string;
  readonly region: string;
  readonly pathStyle: boolean;
  readonly accessKeyId: string;
  readonly secretAccessKey: string;
}

/** A job as sent to the panel (BackupJobSpec). */
export type JobSpecInit = MessageInitShape<typeof BackupJobSpecSchema>;
/** A restore request without job id and confirmation. */
export type RestoreInit = Omit<
  MessageInitShape<typeof RestoreBackupRequestSchema>,
  'jobId' | 'confirmName'
>;
/** A Velero backup request without the cluster id. */
export type VeleroBackupInit = Omit<
  MessageInitShape<typeof CreateVeleroBackupRequestSchema>,
  'clusterId'
>;
/** A Velero restore request without cluster id and confirmation. */
export type VeleroRestoreInit = Omit<
  MessageInitShape<typeof VeleroRestoreRequestSchema>,
  'clusterId' | 'confirmName'
>;

/** Filter of the run history. */
export interface RunFilter {
  readonly jobId?: string;
  readonly serverId?: string;
  readonly kind?: BackupRunKind;
  readonly limit?: number;
  readonly beforeId?: string;
}

/** Typed access to `zenitdeck.api.v1.BackupService` and `VeleroService`. */
@Injectable({ providedIn: 'root' })
export class BackupsApi {
  private readonly client = createClient(BackupService, inject(CONNECT_TRANSPORT));
  private readonly velero = createClient(VeleroService, inject(CONNECT_TRANSPORT));

  async listTargets(signal?: AbortSignal): Promise<BackupTarget[]> {
    return (await this.client.listTargets({}, { signal })).targets;
  }

  createTarget(t: TargetInput): Promise<BackupTarget> {
    return this.client.createTarget({ ...t });
  }

  updateTarget(id: string, version: number, t: TargetInput): Promise<BackupTarget> {
    return this.client.updateTarget({ id, version, ...t });
  }

  async deleteTarget(id: string, confirmName: string): Promise<void> {
    await this.client.deleteTarget({ id, confirmName });
  }

  async listJobs(
    filter: { serverId?: string; clusterId?: string },
    signal?: AbortSignal,
  ): Promise<BackupJob[]> {
    return (
      await this.client.listJobs(
        { serverId: filter.serverId ?? '', clusterId: filter.clusterId ?? '' },
        { signal },
      )
    ).jobs;
  }

  createJob(job: JobSpecInit): Promise<BackupJob> {
    return this.client.createJob({ job });
  }

  updateJob(id: string, version: number, job: JobSpecInit): Promise<BackupJob> {
    return this.client.updateJob({ id, version, job });
  }

  async deleteJob(id: string, confirmName: string): Promise<void> {
    await this.client.deleteJob({ id, confirmName });
  }

  async runJob(id: string): Promise<BackupRun[]> {
    return (await this.client.runJob({ id })).runs;
  }

  async listRuns(f: RunFilter, signal?: AbortSignal): Promise<BackupRun[]> {
    return (
      await this.client.listRuns(
        {
          jobId: f.jobId ?? '',
          serverId: f.serverId ?? '',
          kind: f.kind,
          limit: f.limit ?? 0,
          beforeId: f.beforeId ?? '',
        },
        { signal },
      )
    ).runs;
  }

  listSnapshots(
    jobId: string,
    serverId: string,
    limit: number,
    signal?: AbortSignal,
  ): Promise<ListBackupSnapshotsResponse> {
    return this.client.listSnapshots({ jobId, serverId, limit }, { signal });
  }

  /** Queues a restore; needs a fresh second factor (wrap in StepUp.run). */
  async restore(
    jobId: string,
    confirmName: string,
    r: RestoreInit,
  ): Promise<BackupRun | undefined> {
    return (
      await this.client.restore({ ...r, jobId, confirmName } as MessageInitShape<
        typeof RestoreBackupRequestSchema
      >)
    ).run;
  }

  async runRestoreTest(jobId: string, serverId: string, snapshotId: string): Promise<BackupRun[]> {
    return (await this.client.runRestoreTest({ jobId, serverId, snapshotId })).runs;
  }

  listVeleroBackups(clusterId: string, signal?: AbortSignal): Promise<ListVeleroBackupsResponse> {
    return this.velero.listBackups({ clusterId }, { signal });
  }

  listVeleroSchedules(
    clusterId: string,
    signal?: AbortSignal,
  ): Promise<ListVeleroSchedulesResponse> {
    return this.velero.listSchedules({ clusterId }, { signal });
  }

  async createVeleroBackup(
    clusterId: string,
    b: VeleroBackupInit,
  ): Promise<VeleroBackup | undefined> {
    return (
      await this.velero.createBackup({ ...b, clusterId } as MessageInitShape<
        typeof CreateVeleroBackupRequestSchema
      >)
    ).backup;
  }

  /** Creates a Velero restore; needs a fresh second factor (wrap in StepUp.run). */
  async veleroRestore(
    clusterId: string,
    confirmName: string,
    r: VeleroRestoreInit,
  ): Promise<VeleroRestore | undefined> {
    return (
      await this.velero.restore({ ...r, clusterId, confirmName } as MessageInitShape<
        typeof VeleroRestoreRequestSchema
      >)
    ).restore;
  }
}
