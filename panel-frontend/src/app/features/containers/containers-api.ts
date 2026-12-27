import { Injectable, inject } from '@angular/core';
import { createClient } from '@connectrpc/connect';
import {
  ContainerService,
  ContainerStreamKind,
  type Container,
  type ContainerDetails,
  type ContainerImage,
  type ContainerNetwork,
  type ContainerRuntimeInfo,
  type ContainerVolume,
  type CreateContainerStreamTicketResponse,
  type PruneContainerImagesResponse,
  type PullContainerImageResponse,
  type RemoveContainerImageResponse,
} from '../../../gen/zenitdeck/api/v1/containers_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** Result of {@link ContainersApi.getRuntime}. */
export interface RuntimeState {
  /** False when the agent is not connected. */
  readonly connected: boolean;
  /** Undefined or with an empty `kind` when no runtime was found. */
  readonly runtime: ContainerRuntimeInfo | undefined;
}

/** Container actions without extra parameters. */
export type ContainerAction = 'start' | 'stop' | 'restart';

/** Parameters of a log stream ticket. */
export interface LogTicketParams {
  readonly tailLines: number;
  readonly timestamps: boolean;
}

/** Parameters of an exec stream ticket. */
export interface ExecTicketParams {
  /** Argument array (never a shell string). */
  readonly command: readonly string[];
  readonly user: string;
  readonly cols: number;
  readonly rows: number;
}

/** Typed access to `zenitdeck.api.v1.ContainerService`. */
@Injectable({ providedIn: 'root' })
export class ContainersApi {
  private readonly client = createClient(ContainerService, inject(CONNECT_TRANSPORT));

  async getRuntime(serverId: string, signal?: AbortSignal): Promise<RuntimeState> {
    const res = await this.client.getRuntime({ serverId }, { signal });
    return { connected: res.connected, runtime: res.runtime };
  }

  async listContainers(serverId: string, all: boolean, signal?: AbortSignal): Promise<Container[]> {
    return (await this.client.listContainers({ serverId, all }, { signal })).containers;
  }

  async inspect(
    serverId: string,
    containerId: string,
    signal?: AbortSignal,
  ): Promise<ContainerDetails | undefined> {
    return (await this.client.inspectContainer({ serverId, containerId }, { signal })).details;
  }

  /** Starts, stops or restarts a container and returns it afterwards. */
  async act(
    serverId: string,
    containerId: string,
    action: ContainerAction,
    timeoutSeconds = 0,
  ): Promise<Container | undefined> {
    const req = { serverId, containerId, timeoutSeconds };
    switch (action) {
      case 'start':
        return (await this.client.startContainer(req)).container;
      case 'stop':
        return (await this.client.stopContainer(req)).container;
      case 'restart':
        return (await this.client.restartContainer(req)).container;
    }
  }

  /** Removes a container; `confirmName` must equal its name (the panel checks again). */
  async remove(
    serverId: string,
    containerId: string,
    confirmName: string,
    force: boolean,
    removeVolumes: boolean,
  ): Promise<void> {
    await this.client.removeContainer({ serverId, containerId, confirmName, force, removeVolumes });
  }

  async listImages(serverId: string, signal?: AbortSignal): Promise<ContainerImage[]> {
    return (await this.client.listImages({ serverId }, { signal })).images;
  }

  async pullImage(serverId: string, reference: string): Promise<PullContainerImageResponse> {
    return this.client.pullImage({ serverId, reference });
  }

  async removeImage(
    serverId: string,
    imageId: string,
    force: boolean,
  ): Promise<RemoveContainerImageResponse> {
    return this.client.removeImage({ serverId, imageId, force });
  }

  async pruneImages(serverId: string, all: boolean): Promise<PruneContainerImagesResponse> {
    return this.client.pruneImages({ serverId, all });
  }

  async listVolumes(serverId: string, signal?: AbortSignal): Promise<ContainerVolume[]> {
    return (await this.client.listVolumes({ serverId }, { signal })).volumes;
  }

  async listNetworks(serverId: string, signal?: AbortSignal): Promise<ContainerNetwork[]> {
    return (await this.client.listNetworks({ serverId }, { signal })).networks;
  }

  /** One-time ticket for the log WebSocket. */
  async logTicket(
    serverId: string,
    containerId: string,
    p: LogTicketParams,
  ): Promise<CreateContainerStreamTicketResponse> {
    return this.client.createContainerStreamTicket({
      serverId,
      containerId,
      kind: ContainerStreamKind.LOGS,
      tailLines: p.tailLines,
      timestamps: p.timestamps,
    });
  }

  /** One-time ticket for the exec WebSocket (may need a fresh second factor). */
  async execTicket(
    serverId: string,
    containerId: string,
    p: ExecTicketParams,
    signal?: AbortSignal,
  ): Promise<CreateContainerStreamTicketResponse> {
    return this.client.createContainerStreamTicket(
      {
        serverId,
        containerId,
        kind: ContainerStreamKind.EXEC,
        command: [...p.command],
        user: p.user,
        cols: p.cols,
        rows: p.rows,
      },
      { signal },
    );
  }
}
