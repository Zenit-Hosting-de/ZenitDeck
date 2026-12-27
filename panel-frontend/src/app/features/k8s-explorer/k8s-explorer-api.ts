import { Injectable, inject } from '@angular/core';
import { createClient } from '@connectrpc/connect';
import {
  K8sResourceService,
  type ApplyK8sResourceResponse,
  type CreateK8sExecTicketResponse,
  type GetK8sResourceResponse,
  type K8sEvent,
  type K8sPodLogChunk,
  type K8sResourceEvent,
  type ListK8sAPIResourcesResponse,
  type ListK8sResourcesResponse,
  type RevealK8sSecretResponse,
} from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** A resource type as the explorer addresses it ("" group = core API). */
export interface Gvr {
  readonly group: string;
  readonly version: string;
  readonly resource: string;
}

/** One object of a resource type. */
export interface ObjectRef {
  readonly gvr: Gvr;
  /** Empty for cluster-scoped objects. */
  readonly namespace: string;
  readonly name: string;
}

/** Options of {@link K8sExplorerApi.list}. */
export interface ListOptions {
  readonly namespace: string;
  readonly labelSelector?: string;
  readonly limit?: number;
  readonly continueToken?: string;
}

/** Options of {@link K8sExplorerApi.logs}. */
export interface LogOptions {
  readonly namespace: string;
  readonly pod: string;
  readonly container: string;
  readonly follow: boolean;
  readonly tailLines: number;
  readonly timestamps: boolean;
  readonly previous: boolean;
}

/** Typed access to `zenitdeck.api.v1.K8sResourceService`. */
@Injectable({ providedIn: 'root' })
export class K8sExplorerApi {
  private readonly client = createClient(K8sResourceService, inject(CONNECT_TRANSPORT));

  apiResources(
    clusterId: string,
    refresh = false,
    signal?: AbortSignal,
  ): Promise<ListK8sAPIResourcesResponse> {
    return this.client.listAPIResources({ clusterId, refresh }, { signal });
  }

  list(
    clusterId: string,
    gvr: Gvr,
    options: ListOptions,
    signal?: AbortSignal,
  ): Promise<ListK8sResourcesResponse> {
    return this.client.listResources(
      {
        clusterId,
        gvr: { ...gvr },
        namespace: options.namespace,
        labelSelector: options.labelSelector ?? '',
        limit: options.limit ?? 0,
        continueToken: options.continueToken ?? '',
      },
      { signal },
    );
  }

  get(clusterId: string, ref: ObjectRef, signal?: AbortSignal): Promise<GetK8sResourceResponse> {
    return this.client.getResource(
      { clusterId, gvr: { ...ref.gvr }, namespace: ref.namespace, name: ref.name },
      { signal },
    );
  }

  /** Server stream of the objects (snapshot, SYNCED, then changes). */
  watch(
    clusterId: string,
    gvr: Gvr,
    namespace: string,
    labelSelector: string,
    signal: AbortSignal,
  ): AsyncIterable<K8sResourceEvent> {
    return this.client.watchResources(
      { clusterId, gvr: { ...gvr }, namespace, labelSelector },
      { signal },
    );
  }

  apply(
    clusterId: string,
    yaml: string,
    namespace: string,
    dryRun: boolean,
    force = false,
  ): Promise<ApplyK8sResourceResponse> {
    return this.client.applyResource({ clusterId, yaml, namespace, dryRun, force });
  }

  async delete(clusterId: string, ref: ObjectRef, confirmName: string): Promise<void> {
    await this.client.deleteResource({
      clusterId,
      gvr: { ...ref.gvr },
      namespace: ref.namespace,
      name: ref.name,
      confirmName,
      dryRun: false,
      gracePeriodSeconds: -1n,
    });
  }

  async scale(clusterId: string, ref: ObjectRef, replicas: number): Promise<number> {
    const res = await this.client.scaleResource({
      clusterId,
      gvr: { ...ref.gvr },
      namespace: ref.namespace,
      name: ref.name,
      replicas,
      dryRun: false,
    });
    return res.replicas;
  }

  async restart(clusterId: string, ref: ObjectRef): Promise<void> {
    await this.client.restartWorkload({
      clusterId,
      gvr: { ...ref.gvr },
      namespace: ref.namespace,
      name: ref.name,
      dryRun: false,
    });
  }

  logs(clusterId: string, options: LogOptions, signal: AbortSignal): AsyncIterable<K8sPodLogChunk> {
    return this.client.getPodLogs(
      {
        clusterId,
        namespace: options.namespace,
        pod: options.pod,
        container: options.container,
        follow: options.follow,
        tailLines: options.tailLines,
        sinceSeconds: 0,
        timestamps: options.timestamps,
        previous: options.previous,
      },
      { signal },
    );
  }

  reveal(
    clusterId: string,
    namespace: string,
    name: string,
    key: string,
  ): Promise<RevealK8sSecretResponse> {
    return this.client.revealSecret({ clusterId, namespace, name, key });
  }

  async events(
    clusterId: string,
    involved: { namespace: string; kind: string; name: string; uid: string },
    signal?: AbortSignal,
  ): Promise<K8sEvent[]> {
    return (await this.client.listEvents({ clusterId, ...involved }, { signal })).events;
  }

  execTicket(
    clusterId: string,
    target: { namespace: string; pod: string; container: string; command: readonly string[] },
    cols: number,
    rows: number,
    signal?: AbortSignal,
  ): Promise<CreateK8sExecTicketResponse> {
    return this.client.createExecTicket(
      {
        clusterId,
        namespace: target.namespace,
        pod: target.pod,
        container: target.container,
        command: [...target.command],
        cols,
        rows,
      },
      { signal },
    );
  }
}
