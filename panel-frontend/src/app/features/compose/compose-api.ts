import { Injectable, inject } from '@angular/core';
import { createClient } from '@connectrpc/connect';
import {
  ComposeService,
  type ComposeDeployment,
  type ComposeStack,
  type Container,
  type DeployComposeStackResponse,
  type GetComposeStackResponse,
  type StopComposeStackResponse,
} from '../../../gen/zenitdeck/api/v1/containers_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** Fields of a new stack. */
export interface StackCreate {
  readonly name: string;
  readonly description: string;
  readonly composeYaml: string;
  readonly env: Readonly<Record<string, string>>;
  readonly targetServerIds: readonly string[];
  readonly allowPrivileged: boolean;
}

/** Fields of a stack update (env: set/replace; removeEnvKeys: delete; others kept). */
export interface StackUpdate {
  readonly id: string;
  readonly expectedVersion: number;
  readonly description: string;
  readonly composeYaml: string;
  readonly env: Readonly<Record<string, string>>;
  readonly removeEnvKeys: readonly string[];
  readonly targetServerIds: readonly string[];
  readonly allowPrivileged: boolean;
}

/** Typed access to `zenitdeck.api.v1.ComposeService`. */
@Injectable({ providedIn: 'root' })
export class ComposeApi {
  private readonly client = createClient(ComposeService, inject(CONNECT_TRANSPORT));

  async listStacks(signal?: AbortSignal): Promise<ComposeStack[]> {
    return (await this.client.listStacks({}, { signal })).stacks;
  }

  async getStack(id: string, signal?: AbortSignal): Promise<GetComposeStackResponse> {
    return this.client.getStack({ id }, { signal });
  }

  async createStack(s: StackCreate): Promise<ComposeStack | undefined> {
    const res = await this.client.createStack({
      ...s,
      env: { ...s.env },
      targetServerIds: [...s.targetServerIds],
    });
    return res.stack;
  }

  async updateStack(s: StackUpdate): Promise<ComposeStack | undefined> {
    const res = await this.client.updateStack({
      ...s,
      env: { ...s.env },
      removeEnvKeys: [...s.removeEnvKeys],
      targetServerIds: [...s.targetServerIds],
    });
    return res.stack;
  }

  async deleteStack(id: string, confirmName: string): Promise<void> {
    await this.client.deleteStack({ id, confirmName });
  }

  async deploy(
    id: string,
    serverIds: readonly string[],
    pull: boolean,
    allowPrivileged: boolean,
  ): Promise<DeployComposeStackResponse> {
    return this.client.deployStack({ id, serverIds: [...serverIds], pull, allowPrivileged });
  }

  async stop(
    id: string,
    serverId: string,
    removeVolumes = false,
  ): Promise<StopComposeStackResponse> {
    return this.client.stopStack({ id, serverId, removeVolumes });
  }

  async listDeployments(
    filter: { stackId?: string; serverId?: string } = {},
    signal?: AbortSignal,
  ): Promise<ComposeDeployment[]> {
    const res = await this.client.listDeployments(
      { stackId: filter.stackId ?? '', serverId: filter.serverId ?? '' },
      { signal },
    );
    return res.deployments;
  }

  async ps(id: string, serverId: string, signal?: AbortSignal): Promise<Container[]> {
    return (await this.client.composePs({ id, serverId }, { signal })).containers;
  }
}
