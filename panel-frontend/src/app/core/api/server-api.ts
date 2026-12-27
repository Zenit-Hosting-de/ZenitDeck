import { Injectable, inject, signal } from '@angular/core';
import { createClient } from '@connectrpc/connect';
import {
  ServerService,
  type CreateEnrollTokenResponse,
  type EnrollToken,
  type Server,
} from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from './transport';

/** Label map as used by the API. */
export type Labels = Record<string, string>;

/** Parameters of {@link ServerApi.createEnrollToken}. */
export interface EnrollTokenParams {
  /** Server name; empty uses the hostname of the agent. */
  readonly name: string;
  readonly labels: Labels;
  /** Lifetime in seconds; 0 uses the panel default. */
  readonly ttlSeconds: number;
}

/** Typed access to `zenitdeck.api.v1.ServerService`. */
@Injectable({ providedIn: 'root' })
export class ServerApi {
  private readonly client = createClient(ServerService, inject(CONNECT_TRANSPORT));
  private readonly tokenChanges = signal(0);

  /**
   * Counter that grows whenever this client created or revoked an enrollment
   * token, so views of the open tokens can reload without knowing each other.
   */
  readonly enrollTokensChanged = this.tokenChanges.asReadonly();

  /** Lists servers whose labels contain every entry of `labels`. */
  async listServers(labels: Labels, signal?: AbortSignal): Promise<Server[]> {
    const res = await this.client.listServers({ labels }, { signal });
    return res.servers;
  }

  /** Loads one server; fails with `NotFound` for an unknown id. */
  async getServer(id: string, signal?: AbortSignal): Promise<Server> {
    const res = await this.client.getServer({ id }, { signal });
    if (!res.server) {
      throw new Error(`GetServer returned no server for ${id}`);
    }
    return res.server;
  }

  /** Replaces all labels of a server and returns the updated server. */
  async updateLabels(id: string, labels: Labels): Promise<Server> {
    const res = await this.client.updateServerLabels({ id, labels });
    if (!res.server) {
      throw new Error(`UpdateServerLabels returned no server for ${id}`);
    }
    return res.server;
  }

  /** Deletes a server. `confirmName` must equal the server name; the panel checks it. */
  async deleteServer(id: string, confirmName: string): Promise<void> {
    await this.client.deleteServer({ id, confirmName });
  }

  /**
   * Revokes every certificate of the server's agent and returns how many were
   * revoked. `confirmName` must equal the server name; the panel checks it.
   */
  async revokeAgentCertificates(id: string, confirmName: string): Promise<number> {
    const res = await this.client.revokeAgentCertificates({ id, confirmName });
    return res.revoked;
  }

  /** Sends a ping action to the agent and returns the round trip in milliseconds. */
  async ping(id: string): Promise<number> {
    const res = await this.client.pingServer({ id });
    return res.roundTripMs;
  }

  /**
   * Creates a one-time enrollment token together with the install command,
   * the verified install command and the release key fingerprint.
   */
  async createEnrollToken(params: EnrollTokenParams): Promise<CreateEnrollTokenResponse> {
    const res = await this.client.createEnrollToken({
      name: params.name,
      labels: params.labels,
      ttlSeconds: params.ttlSeconds,
    });
    this.tokenChanges.update((n) => n + 1);
    return res;
  }

  /** Lists the open enrollment tokens (neither used nor expired), never their values. */
  async listEnrollTokens(signal?: AbortSignal): Promise<EnrollToken[]> {
    const res = await this.client.listEnrollTokens({}, { signal });
    return res.tokens;
  }

  /** Revokes an open enrollment token (admins); a registration with it then fails. */
  async revokeEnrollToken(id: string): Promise<void> {
    await this.client.revokeEnrollToken({ id });
    this.tokenChanges.update((n) => n + 1);
  }
}
