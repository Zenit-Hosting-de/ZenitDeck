import { Injectable, inject } from '@angular/core';
import { createClient } from '@connectrpc/connect';
import {
  AccountService,
  type ListAuthorizedKeysResponse,
  type ServerGroup,
  type ServerUser,
  type SetAuthorizedKeysResponse,
  type SudoMode,
} from '../../../gen/zenitdeck/api/v1/accounts_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** Parameters of {@link AccountsApi.createUser}. */
export interface CreateUserParams {
  readonly name: string;
  /** Fixed uid; `undefined` lets the system choose. */
  readonly uid?: number;
  /** Absolute path of an allowed shell; empty uses the system default. */
  readonly shell: string;
  readonly comment: string;
  readonly groups: readonly string[];
  readonly createHome: boolean;
  readonly sudo: SudoMode;
}

/** Parameters of {@link AccountsApi.modifyUser}; unset fields stay unchanged. */
export interface ModifyUserParams {
  readonly name: string;
  readonly shell?: string;
  readonly comment?: string;
  readonly locked?: boolean;
  readonly addGroups: readonly string[];
  readonly removeGroups: readonly string[];
}

/** Typed access to `zenitdeck.api.v1.AccountService` (users, groups, sudo, authorized_keys). */
@Injectable({ providedIn: 'root' })
export class AccountsApi {
  private readonly client = createClient(AccountService, inject(CONNECT_TRANSPORT));

  /** Local users of a server; `includeSystem` adds accounts below UID_MIN. */
  async listUsers(
    serverId: string,
    includeSystem: boolean,
    signal?: AbortSignal,
  ): Promise<ServerUser[]> {
    return (await this.client.listServerUsers({ serverId, includeSystem }, { signal })).users;
  }

  /** Local groups of a server. */
  async listGroups(
    serverId: string,
    includeSystem: boolean,
    signal?: AbortSignal,
  ): Promise<ServerGroup[]> {
    return (await this.client.listServerGroups({ serverId, includeSystem }, { signal })).groups;
  }

  /** Creates a user (admin, fresh second factor). */
  async createUser(serverId: string, params: CreateUserParams): Promise<ServerUser | undefined> {
    const res = await this.client.createServerUser({
      serverId,
      name: params.name,
      uid: params.uid,
      shell: params.shell,
      comment: params.comment,
      groups: [...params.groups],
      createHome: params.createHome,
      sudo: params.sudo,
    });
    return res.user;
  }

  /** Changes shell, comment, lock state or group membership (admin, fresh second factor). */
  async modifyUser(serverId: string, params: ModifyUserParams): Promise<ServerUser | undefined> {
    const res = await this.client.modifyServerUser({
      serverId,
      name: params.name,
      shell: params.shell,
      comment: params.comment,
      locked: params.locked,
      addGroups: [...params.addGroups],
      removeGroups: [...params.removeGroups],
    });
    return res.user;
  }

  /** Deletes a user. `confirmName` must equal `name`; the panel checks it. */
  async deleteUser(
    serverId: string,
    name: string,
    confirmName: string,
    removeHome: boolean,
  ): Promise<void> {
    await this.client.deleteServerUser({ serverId, name, confirmName, removeHome });
  }

  /** Sets the managed sudo right of a user and returns the resulting mode. */
  async setSudo(serverId: string, name: string, mode: SudoMode): Promise<SudoMode> {
    return (await this.client.setServerSudo({ serverId, name, mode })).mode;
  }

  /** Managed block as observed, foreign entries and the desired keys of one user. */
  listAuthorizedKeys(
    serverId: string,
    user: string,
    signal?: AbortSignal,
  ): Promise<ListAuthorizedKeysResponse> {
    return this.client.listAuthorizedKeys({ serverId, user }, { signal });
  }

  /**
   * Replaces the server-level library keys and the inline keys of a user and
   * pushes the effective keys (operator).
   */
  setAuthorizedKeys(
    serverId: string,
    user: string,
    keyIds: readonly string[],
    inlineKeys: readonly string[],
  ): Promise<SetAuthorizedKeysResponse> {
    return this.client.setAuthorizedKeys({
      serverId,
      user,
      keyIds: [...keyIds],
      inlineKeys: [...inlineKeys],
    });
  }
}
