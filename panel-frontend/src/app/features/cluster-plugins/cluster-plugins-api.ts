import { Injectable, inject } from '@angular/core';
import { createClient } from '@connectrpc/connect';
import {
  CephOsdOp,
  ClusterPluginService,
  PluginMemberOperation,
  type PluginPlan,
  type PluginStatus,
} from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** Result of a state-changing plugin call. */
export interface PluginActionResult {
  /** Short result text of the panel. */
  readonly message: string;
  readonly auditId: string;
}

/** A server of a membership plan with the cluster roles of a joining server. */
export interface PlanMemberInput {
  readonly serverId: string;
  readonly roles: readonly string[];
}

/** Result of ExecutePlan: the queued job and the plan the panel runs. */
export interface PlanExecution {
  readonly jobId: string;
  readonly plan: PluginPlan | undefined;
  readonly auditId: string;
}

/** Typed access to `zenitdeck.api.v1.ClusterPluginService`. */
@Injectable({ providedIn: 'root' })
export class ClusterPluginsApi {
  private readonly client = createClient(ClusterPluginService, inject(CONNECT_TRANSPORT));

  async getStatus(clusterId: string, signal?: AbortSignal): Promise<PluginStatus> {
    const res = await this.client.getPluginStatus({ clusterId }, { signal });
    if (!res.status) {
      throw new Error(`GetPluginStatus returned no status for ${clusterId}`);
    }
    return res.status;
  }

  /** OSD out/in (operator) or purge (admin, `confirmName` = "osd.<id>", fresh TOTP). */
  async cephOsd(
    clusterId: string,
    osdId: number,
    op: CephOsdOp,
    confirmName = '',
  ): Promise<PluginActionResult> {
    const res = await this.client.cephOsdAction({ clusterId, osdId, op, confirmName });
    return { message: res.message, auditId: res.auditId };
  }

  /** Patroni switchover or manual failover; `confirmName` is the cluster name. */
  async patroniSwitchover(
    clusterId: string,
    candidate: string,
    failover: boolean,
    confirmName: string,
  ): Promise<PluginActionResult> {
    const res = await this.client.patroniSwitchover({ clusterId, candidate, failover, confirmName });
    return { message: res.message, auditId: res.auditId };
  }

  /** Forced Sentinel failover of one master; `confirmName` is the cluster name. */
  async redisFailover(
    clusterId: string,
    masterName: string,
    confirmName: string,
  ): Promise<PluginActionResult> {
    const res = await this.client.redisFailover({ clusterId, masterName, confirmName });
    return { message: res.message, auditId: res.auditId };
  }

  /** Renders the join/remove plan of a plugin cluster; nothing is executed. */
  async planMembers(
    clusterId: string,
    operation: PluginMemberOperation,
    members: readonly PlanMemberInput[],
    signal?: AbortSignal,
  ): Promise<PluginPlan> {
    const res = await this.client.planMembers(
      { clusterId, operation, members: members.map((m) => ({ serverId: m.serverId, roles: [...m.roles] })) },
      { signal },
    );
    if (!res.plan) {
      throw new Error(`PlanMembers returned no plan for ${clusterId}`);
    }
    return res.plan;
  }

  /**
   * Plans again on the panel and runs the plan as a job. Destructive plans
   * need `confirmName` = cluster name, the role admin and a fresh second
   * factor; `pveRootPassword` only when a step needs it.
   */
  async executePlan(
    clusterId: string,
    operation: PluginMemberOperation,
    members: readonly PlanMemberInput[],
    confirmName = '',
    pveRootPassword = '',
  ): Promise<PlanExecution> {
    const res = await this.client.executePlan({
      clusterId,
      operation,
      members: members.map((m) => ({ serverId: m.serverId, roles: [...m.roles] })),
      confirmName,
      pveRootPassword,
    });
    return { jobId: res.jobId, plan: res.plan, auditId: res.auditId };
  }
}
