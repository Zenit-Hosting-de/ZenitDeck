import { Injectable, inject } from '@angular/core';
import { createClient } from '@connectrpc/connect';
import {
  ProvNodeRole,
  ProvisioningService,
  type ProvDistribution,
  type ProvPlan,
  type ProvPreflightReport,
  type ProvRun,
  type ProvSnapshot,
} from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import type { Timestamp } from '@bufbuild/protobuf/wkt';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import type { MemberSelection, NodeRole } from './members-model';

/** Input of {@link ProvisioningApi.planCreate}. */
export interface CreateClusterInput {
  readonly name: string;
  readonly distribution: string;
  /** Configuration object (JSON schema of the distribution), serialized here. */
  readonly config: Readonly<Record<string, unknown>>;
  /** First control-plane member is the init server. */
  readonly members: readonly MemberSelection[];
  /** Only when the configuration has an S3 target. */
  readonly s3?: { readonly accessKey: string; readonly secretKey: string };
}

/** Rollout strategy of an upgrade. */
export interface UpgradeStrategyInput {
  readonly batchSize: number;
  readonly maxFailures: number;
  readonly pauseBetweenSeconds: number;
  /** 0 = panel default. */
  readonly healthWaitSeconds: number;
}

/** A plan together with the preflight report it was built from. */
export interface PlanWithReport {
  readonly plan: ProvPlan;
  readonly report?: ProvPreflightReport;
}

/** Maps a wizard role to the proto enum. */
export function toProvRole(role: NodeRole): ProvNodeRole {
  return role === 'control-plane' ? ProvNodeRole.CONTROL_PLANE : ProvNodeRole.WORKER;
}

function members(list: readonly MemberSelection[]) {
  return list.map((m) => ({ serverId: m.serverId, role: toProvRole(m.role) }));
}

function requirePlan(plan: ProvPlan | undefined, rpc: string): ProvPlan {
  if (!plan) {
    throw new Error(`${rpc} returned no plan`);
  }
  return plan;
}

function requireRun(run: ProvRun | undefined, rpc: string): ProvRun {
  if (!run) {
    throw new Error(`${rpc} returned no run`);
  }
  return run;
}

/**
 * Typed access to `zenitdeck.api.v1.ProvisioningService` (k3s/RKE2
 * provisioning, node changes, upgrades, etcd snapshots). Every change is
 * two-phase: `plan*` stores a plan, the matching confirm call starts it.
 */
@Injectable({ providedIn: 'root' })
export class ProvisioningApi {
  private readonly client = createClient(ProvisioningService, inject(CONNECT_TRANSPORT));

  /** Distributions with allowed versions and configuration schema. */
  async getDistributions(signal?: AbortSignal): Promise<ProvDistribution[]> {
    return (await this.client.getDistributions({}, { signal })).distributions;
  }

  /** Preflight of planned nodes (panel facts and agent checks). */
  async preflight(
    distribution: string,
    config: Readonly<Record<string, unknown>>,
    list: readonly MemberSelection[],
    signal?: AbortSignal,
  ): Promise<ProvPreflightReport | undefined> {
    const res = await this.client.preflightCluster(
      { distribution, configJson: JSON.stringify(config), members: members(list) },
      { signal },
    );
    return res.report;
  }

  /** Plans a new cluster; the answer carries the preflight report as well. */
  async planCreate(input: CreateClusterInput): Promise<PlanWithReport> {
    const res = await this.client.planCreateCluster({
      name: input.name,
      distribution: input.distribution,
      configJson: JSON.stringify(input.config),
      members: members(input.members),
      s3Credentials: input.s3
        ? { accessKey: input.s3.accessKey, secretKey: input.s3.secretKey }
        : undefined,
    });
    return { plan: requirePlan(res.plan, 'PlanCreateCluster'), report: res.report };
  }

  /** Confirms a create plan. */
  async createCluster(runId: string): Promise<ProvRun> {
    return requireRun(
      (await this.client.createCluster({ runId, confirm: true })).run,
      'CreateCluster',
    );
  }

  async planJoin(clusterId: string, list: readonly MemberSelection[]): Promise<PlanWithReport> {
    const res = await this.client.planJoin({ clusterId, members: members(list) });
    return { plan: requirePlan(res.plan, 'PlanJoin'), report: res.report };
  }

  async joinNodes(runId: string): Promise<ProvRun> {
    return requireRun((await this.client.joinNodes({ runId, confirm: true })).run, 'JoinNodes');
  }

  async planRemove(clusterId: string, serverIds: readonly string[]): Promise<ProvPlan> {
    return requirePlan(
      (await this.client.planRemove({ clusterId, serverIds: [...serverIds] })).plan,
      'PlanRemove',
    );
  }

  /** Confirms a remove plan; `confirmName` must equal the cluster name. */
  async removeNodes(runId: string, confirmName: string): Promise<ProvRun> {
    return requireRun(
      (await this.client.removeNodes({ runId, confirm: true, confirmName })).run,
      'RemoveNodes',
    );
  }

  async planUpgrade(
    clusterId: string,
    targetVersion: string,
    strategy: UpgradeStrategyInput,
  ): Promise<ProvPlan> {
    return requirePlan(
      (await this.client.planUpgrade({ clusterId, targetVersion, strategy: { ...strategy } })).plan,
      'PlanUpgrade',
    );
  }

  async upgradeCluster(runId: string): Promise<ProvRun> {
    return requireRun(
      (await this.client.upgradeCluster({ runId, confirm: true })).run,
      'UpgradeCluster',
    );
  }

  /** etcd snapshots of a cluster, newest first, and the time of the last sync. */
  async listSnapshots(
    clusterId: string,
    limit = 0,
    signal?: AbortSignal,
  ): Promise<{ snapshots: ProvSnapshot[]; syncedAt?: Timestamp }> {
    const res = await this.client.listSnapshots({ clusterId, limit }, { signal });
    return { snapshots: res.snapshots, syncedAt: res.syncedAt };
  }

  /** Starts an on-demand snapshot (`local` or `s3`). */
  async createSnapshot(clusterId: string, storage: string): Promise<ProvRun> {
    return requireRun(
      (await this.client.createSnapshot({ clusterId, storage })).run,
      'CreateSnapshot',
    );
  }

  /** Plans a restore (no confirmation needed). */
  async planRestore(clusterId: string, snapshotId: string): Promise<ProvPlan> {
    return requirePlan(
      (await this.client.restoreSnapshot({ clusterId, snapshotId, planOnly: true })).plan,
      'RestoreSnapshot',
    );
  }

  /** Confirms a restore plan; `confirmName` must equal the cluster name. */
  async restoreSnapshot(
    clusterId: string,
    snapshotId: string,
    runId: string,
    confirmName: string,
  ): Promise<ProvRun> {
    const res = await this.client.restoreSnapshot({
      clusterId,
      snapshotId,
      runId,
      confirm: true,
      confirmName,
    });
    return requireRun(res.run, 'RestoreSnapshot');
  }

  async getRun(runId: string, signal?: AbortSignal): Promise<ProvRun> {
    return requireRun(
      (await this.client.getProvisioningRun({ runId }, { signal })).run,
      'GetProvisioningRun',
    );
  }

  async listRuns(clusterId: string, limit = 0, signal?: AbortSignal): Promise<ProvRun[]> {
    return (await this.client.listProvisioningRuns({ clusterId, limit }, { signal })).runs;
  }
}
