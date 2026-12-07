import { Injectable, inject } from '@angular/core';
import { createClient } from '@connectrpc/connect';
import {
  K8sNodeService,
  type GetK8sNodeResponse,
  type K8sNodeItem,
  type ListK8sNodesResponse,
} from '../../../gen/zenitdeck/api/v1/k8snodes_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** Options of {@link K8sNodesApi.drainNode}. */
export interface DrainOptions {
  readonly deleteEmptyDirData: boolean;
  readonly force: boolean;
  /** 0: panel default. */
  readonly timeoutSeconds: number;
  /** -1: the pods' own grace period. */
  readonly gracePeriodSeconds: number;
}

/** A user taint as the dialog edits it. */
export interface TaintInput {
  readonly key: string;
  readonly value: string;
  readonly effect: string;
}

/** Typed access to `zenitdeck.api.v1.K8sNodeService`. */
@Injectable({ providedIn: 'root' })
export class K8sNodesApi {
  private readonly client = createClient(K8sNodeService, inject(CONNECT_TRANSPORT));

  listNodes(clusterId: string, signal?: AbortSignal): Promise<ListK8sNodesResponse> {
    return this.client.listNodes({ clusterId }, { signal });
  }

  async getNode(
    clusterId: string,
    name: string,
    signal?: AbortSignal,
  ): Promise<GetK8sNodeResponse> {
    const res = await this.client.getNode({ clusterId, name }, { signal });
    if (!res.node) {
      throw new Error(`GetNode returned no node for ${name}`);
    }
    return res;
  }

  async cordon(clusterId: string, name: string): Promise<K8sNodeItem | undefined> {
    return (await this.client.cordonNode({ clusterId, name })).node;
  }

  async uncordon(clusterId: string, name: string): Promise<K8sNodeItem | undefined> {
    return (await this.client.uncordonNode({ clusterId, name })).node;
  }

  /** Starts the drain job; `confirmName` must equal `name`. Returns the job id. */
  async drain(
    clusterId: string,
    name: string,
    confirmName: string,
    options: DrainOptions,
  ): Promise<string> {
    const res = await this.client.drainNode({
      clusterId,
      name,
      confirmName,
      deleteEmptydirData: options.deleteEmptyDirData,
      force: options.force,
      timeoutSeconds: options.timeoutSeconds,
      gracePeriodSeconds: options.gracePeriodSeconds,
    });
    return res.jobId;
  }

  async setLabels(
    clusterId: string,
    name: string,
    set: Readonly<Record<string, string>>,
    remove: readonly string[],
  ): Promise<K8sNodeItem | undefined> {
    return (
      await this.client.setNodeLabels({ clusterId, name, set: { ...set }, remove: [...remove] })
    ).node;
  }

  async setTaints(
    clusterId: string,
    name: string,
    taints: readonly TaintInput[],
  ): Promise<K8sNodeItem | undefined> {
    return (
      await this.client.setNodeTaints({
        clusterId,
        name,
        taints: taints.map((t) => ({ key: t.key, value: t.value, effect: t.effect })),
      })
    ).node;
  }
}
