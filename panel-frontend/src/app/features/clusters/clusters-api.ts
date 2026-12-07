import { Injectable, inject } from '@angular/core';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { createClient } from '@connectrpc/connect';
import {
  LogicalClusterService,
  MaintenanceService,
  type ClusterHealth,
  type ClusterMember,
  type ConfigItem,
  type GetClusterResponse,
  type GetDriftReportResponse,
  type ListClustersResponse,
  type ListConfigItemsResponse,
  type LogicalCluster,
  type MaintenanceWindow,
  type Rollout,
  type RolloutStrategy,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** A server with its roles, for AddMembers and CreateCluster. */
export interface MemberInput {
  readonly serverId: string;
  readonly roles: readonly string[];
}

/** Parameters of {@link ClustersApi.createCluster}. */
export interface ClusterInput {
  readonly name: string;
  /** Empty means "generic". */
  readonly type?: string;
  readonly description: string;
  /** Type configuration as JSON; empty means "{}". */
  readonly configJson?: string;
  readonly members?: readonly MemberInput[];
}

/** Parameters of {@link ClustersApi.putConfigItem}. */
export interface ConfigItemInput {
  readonly clusterId: string;
  /** Empty creates a new item. */
  readonly itemId: string;
  readonly name: string;
  readonly kind: string;
  readonly specJson: string;
  readonly roles: readonly string[];
  /** The version the user edited; 0 for a new item. */
  readonly expectedVersion: number;
}

/** Parameters of {@link ClustersApi.reconcile}. */
export interface ReconcileInput {
  readonly clusterId: string;
  readonly itemIds: readonly string[];
  readonly serverIds: readonly string[];
  readonly strategy: RolloutStrategy;
  readonly onlyDrifted: boolean;
  readonly includeMaintenance: boolean;
}

const members = (list: readonly MemberInput[] = []) =>
  list.map((m) => ({ serverId: m.serverId, roles: [...m.roles] }));

/** Typed access to `zenitdeck.api.v1.LogicalClusterService`. */
@Injectable({ providedIn: 'root' })
export class ClustersApi {
  private readonly client = createClient(LogicalClusterService, inject(CONNECT_TRANSPORT));

  /** All clusters (or those `serverId` is a member of) and the registered types. */
  listClusters(serverId = '', signal?: AbortSignal): Promise<ListClustersResponse> {
    return this.client.listClusters({ serverId }, { signal });
  }

  /** One cluster with its members. */
  async getCluster(clusterId: string, signal?: AbortSignal): Promise<GetClusterResponse> {
    const res = await this.client.getCluster({ clusterId }, { signal });
    if (!res.cluster) {
      throw new Error(`GetCluster returned no cluster for ${clusterId}`);
    }
    return res;
  }

  async createCluster(input: ClusterInput): Promise<LogicalCluster> {
    const res = await this.client.createCluster({
      name: input.name,
      type: input.type ?? '',
      description: input.description,
      configJson: input.configJson ?? '',
      members: members(input.members),
    });
    return required(res.cluster, 'CreateCluster');
  }

  async updateCluster(
    clusterId: string,
    input: { name: string; description: string; configJson: string },
  ): Promise<LogicalCluster> {
    const res = await this.client.updateCluster({ clusterId, ...input });
    return required(res.cluster, 'UpdateCluster');
  }

  /** Deletes the cluster; `confirmName` must equal its name. */
  async deleteCluster(clusterId: string, confirmName: string): Promise<void> {
    await this.client.deleteCluster({ clusterId, confirmName });
  }

  async addMembers(clusterId: string, list: readonly MemberInput[]): Promise<ClusterMember[]> {
    return (await this.client.addMembers({ clusterId, members: members(list) })).members;
  }

  async removeMembers(clusterId: string, serverIds: readonly string[]): Promise<ClusterMember[]> {
    return (await this.client.removeMembers({ clusterId, serverIds: [...serverIds] })).members;
  }

  async updateMemberRoles(
    clusterId: string,
    serverId: string,
    roles: readonly string[],
  ): Promise<ClusterMember | undefined> {
    return (await this.client.updateMemberRoles({ clusterId, serverId, roles: [...roles] }))
      .member;
  }

  async getClusterHealth(clusterId: string, signal?: AbortSignal): Promise<ClusterHealth> {
    const res = await this.client.getClusterHealth({ clusterId }, { signal });
    return required(res.health, 'GetClusterHealth');
  }

  listConfigItems(clusterId: string, signal?: AbortSignal): Promise<ListConfigItemsResponse> {
    return this.client.listConfigItems({ clusterId }, { signal });
  }

  async putConfigItem(input: ConfigItemInput): Promise<ConfigItem> {
    const res = await this.client.putConfigItem({ ...input, roles: [...input.roles] });
    return required(res.item, 'PutConfigItem');
  }

  async deleteConfigItem(clusterId: string, itemId: string): Promise<void> {
    await this.client.deleteConfigItem({ clusterId, itemId });
  }

  /** Enqueues a drift check; returns the job id (UpdateService.WatchJob). */
  async checkDrift(
    clusterId: string,
    itemIds: readonly string[] = [],
    serverIds: readonly string[] = [],
  ): Promise<string> {
    return (
      await this.client.checkDrift({ clusterId, itemIds: [...itemIds], serverIds: [...serverIds] })
    ).jobId;
  }

  getDriftReport(clusterId: string, signal?: AbortSignal): Promise<GetDriftReportResponse> {
    return this.client.getDriftReport({ clusterId }, { signal });
  }

  /** Starts the staged rollout that applies the items. */
  async reconcile(input: ReconcileInput): Promise<Rollout> {
    const res = await this.client.reconcile({
      clusterId: input.clusterId,
      itemIds: [...input.itemIds],
      serverIds: [...input.serverIds],
      strategy: input.strategy,
      onlyDrifted: input.onlyDrifted,
      includeMaintenance: input.includeMaintenance,
    });
    return required(res.rollout, 'Reconcile');
  }
}

/** Typed access to `zenitdeck.api.v1.MaintenanceService`. */
@Injectable({ providedIn: 'root' })
export class MaintenanceApi {
  private readonly client = createClient(MaintenanceService, inject(CONNECT_TRANSPORT));

  async listMaintenance(signal?: AbortSignal): Promise<MaintenanceWindow[]> {
    return (await this.client.listMaintenance({}, { signal })).windows;
  }

  async setMaintenance(serverId: string, until: Date, reason: string): Promise<MaintenanceWindow> {
    const res = await this.client.setMaintenance({
      serverId,
      until: timestampFromDate(until),
      reason,
    });
    return required(res.window, 'SetMaintenance');
  }

  async clearMaintenance(serverId: string): Promise<void> {
    await this.client.clearMaintenance({ serverId });
  }
}

function required<T>(value: T | undefined, method: string): T {
  if (value === undefined) {
    throw new Error(`${method} returned no result`);
  }
  return value;
}
