import { Injectable, inject } from '@angular/core';
import { createClient } from '@connectrpc/connect';
import {
  GameserverService,
  type CreateGameserverConsoleTicketResponse,
  type CreateGameserverInstanceResponse,
  type GameserverInstance,
  type GameserverTemplate,
} from '../../../gen/zenitdeck/api/v1/gameservers_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** Fields of a new instance. */
export interface InstanceCreate {
  readonly serverId: string;
  readonly name: string;
  readonly templateId: string;
  readonly gameVersion: string;
  readonly settings: Readonly<Record<string, string>>;
  readonly start: boolean;
}

/** A settings change (settings: set; resetKeys: back to the default). */
export interface InstanceUpdate {
  readonly id: string;
  readonly expectedVersion: number;
  readonly settings: Readonly<Record<string, string>>;
  readonly resetKeys: readonly string[];
  readonly restart: boolean;
}

/** Start, stop or restart. */
export type ControlVerb = 'start' | 'stop' | 'restart';

/** Typed access to `zenitdeck.api.v1.GameserverService`. */
@Injectable({ providedIn: 'root' })
export class GameserversApi {
  private readonly client = createClient(GameserverService, inject(CONNECT_TRANSPORT));

  async listTemplates(signal?: AbortSignal): Promise<GameserverTemplate[]> {
    return (await this.client.listTemplates({}, { signal })).templates;
  }

  /** Lists instances; `refresh` asks the agents for the live status first. */
  async listInstances(refresh: boolean, signal?: AbortSignal): Promise<GameserverInstance[]> {
    return (await this.client.listInstances({ refresh }, { signal })).instances;
  }

  async getInstance(id: string, signal?: AbortSignal): Promise<GameserverInstance | undefined> {
    return (await this.client.getInstance({ id, players: true }, { signal })).instance;
  }

  async create(c: InstanceCreate): Promise<CreateGameserverInstanceResponse> {
    return this.client.createInstance({ ...c, settings: { ...c.settings } });
  }

  async update(u: InstanceUpdate): Promise<GameserverInstance | undefined> {
    const res = await this.client.updateInstance({
      ...u,
      settings: { ...u.settings },
      resetKeys: [...u.resetKeys],
    });
    return res.instance;
  }

  async control(id: string, verb: ControlVerb): Promise<GameserverInstance | undefined> {
    switch (verb) {
      case 'start':
        return (await this.client.startInstance({ id })).instance;
      case 'stop':
        return (await this.client.stopInstance({ id })).instance;
      case 'restart':
        return (await this.client.restartInstance({ id })).instance;
    }
  }

  /** Queues the game update; returns the job id. */
  async updateGame(id: string, gameVersion: string, validate: boolean): Promise<string> {
    return (await this.client.updateGame({ id, gameVersion, validate })).jobId;
  }

  /** Queues the update check (all servers for an empty id); returns the job id. */
  async checkUpdates(serverId = ''): Promise<string> {
    return (await this.client.checkGameUpdates({ serverId })).jobId;
  }

  /** Queues the removal; `confirmName` must equal the instance name. */
  async remove(id: string, confirmName: string, removeData: boolean): Promise<string> {
    return (await this.client.deleteInstance({ id, confirmName, removeData })).jobId;
  }

  async sendCommand(id: string, command: string): Promise<string> {
    return (await this.client.sendConsoleCommand({ id, command })).output;
  }

  async consoleTicket(
    id: string,
    tailLines: number,
    signal?: AbortSignal,
  ): Promise<CreateGameserverConsoleTicketResponse> {
    return this.client.createConsoleTicket({ id, tailLines }, { signal });
  }
}
