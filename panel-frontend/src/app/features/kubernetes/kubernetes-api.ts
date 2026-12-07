import { Injectable, inject } from '@angular/core';
import { createClient } from '@connectrpc/connect';
import {
  KubernetesService,
  type CreateK8sImportResponse,
  type CreateKubeconfigResponse,
  type GetK8sClusterResponse,
  type K8sAgentMode,
  type K8sCluster,
  type K8sMembership,
  type KubeconfigToken,
  type ListK8sRoleBindingsResponse,
  type SetK8sRoleBindingResponse,
} from '../../../gen/zenitdeck/api/v1/kubernetes_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** Parameters of {@link KubernetesApi.listTokens}. */
export interface TokenFilter {
  /** Admins only: tokens of every user. */
  readonly allUsers?: boolean;
  /** Empty: every cluster. */
  readonly clusterId?: string;
  /** Also revoked and expired tokens. */
  readonly includeEnded?: boolean;
}

/** Parameters of {@link KubernetesApi.setRoleBinding}. */
export interface RoleBindingInput {
  readonly clusterId: string;
  /** Empty: cluster wide. */
  readonly namespace: string;
  readonly subjectKind: 'role' | 'user';
  readonly subject: string;
  readonly clusterRole: string;
}

/** Typed access to `zenitdeck.api.v1.KubernetesService`. */
@Injectable({ providedIn: 'root' })
export class KubernetesApi {
  private readonly client = createClient(KubernetesService, inject(CONNECT_TRANSPORT));

  async listClusters(signal?: AbortSignal): Promise<K8sCluster[]> {
    return (await this.client.listClusters({}, { signal })).clusters;
  }

  /** One cluster with nodes and link suggestions. */
  async getCluster(id: string, signal?: AbortSignal): Promise<GetK8sClusterResponse> {
    const res = await this.client.getCluster({ id }, { signal });
    if (!res.cluster) {
      throw new Error(`GetCluster returned no cluster for ${id}`);
    }
    return res;
  }

  /** Creates the cluster record and the one-time import token. */
  createImport(name: string, mode: K8sAgentMode): Promise<CreateK8sImportResponse> {
    return this.client.createImport({ name, mode });
  }

  /** Removes the cluster; `confirmName` must equal its name. Returns the cleanup command. */
  async deleteCluster(id: string, confirmName: string): Promise<string> {
    return (await this.client.deleteCluster({ id, confirmName })).cleanupCommand;
  }

  /** Issues a kubeconfig for the caller; `ttlSeconds` 0 means the panel default. */
  createKubeconfig(
    clusterId: string,
    ttlSeconds: number,
    name: string,
  ): Promise<CreateKubeconfigResponse> {
    return this.client.createKubeconfig({ clusterId, ttlSeconds, name });
  }

  async listTokens(filter: TokenFilter = {}, signal?: AbortSignal): Promise<KubeconfigToken[]> {
    const res = await this.client.listKubeconfigTokens(
      {
        allUsers: filter.allUsers ?? false,
        clusterId: filter.clusterId ?? '',
        includeEnded: filter.includeEnded ?? false,
      },
      { signal },
    );
    return res.tokens;
  }

  async revokeToken(id: string): Promise<void> {
    await this.client.revokeKubeconfigToken({ id });
  }

  listRoleBindings(clusterId: string, signal?: AbortSignal): Promise<ListK8sRoleBindingsResponse> {
    return this.client.listRoleBindings({ clusterId }, { signal });
  }

  setRoleBinding(input: RoleBindingInput): Promise<SetK8sRoleBindingResponse> {
    return this.client.setRoleBinding({ ...input });
  }

  /** Deletes a binding; returns the reconcile error ('' when the cluster was updated). */
  async deleteRoleBinding(id: string): Promise<string> {
    return (await this.client.deleteRoleBinding({ id })).reconcileError;
  }

  async confirmNodeLink(
    clusterId: string,
    serverId: string,
    nodeName: string,
    role: string,
  ): Promise<K8sMembership | undefined> {
    return (await this.client.confirmNodeLink({ clusterId, serverId, nodeName, role })).membership;
  }

  async unlinkNode(clusterId: string, serverId: string): Promise<void> {
    await this.client.unlinkNode({ clusterId, serverId });
  }
}
