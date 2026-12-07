import { Injectable, inject } from '@angular/core';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { createClient } from '@connectrpc/connect';
import {
  SSHKeyLibraryService,
  SSHKeyTargetSchema,
  type SSHKey,
  type SSHKeyAssignment,
  type SSHKeyTarget,
} from '../../../gen/zenitdeck/api/v1/accounts_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** Target of an assignment or sync, as the UI handles it. */
export interface KeyTarget {
  readonly kind: 'server' | 'cluster';
  readonly id: string;
}

/** Converts a {@link KeyTarget} into the proto message. */
export function toTargetMessage(target: KeyTarget): SSHKeyTarget {
  return create(SSHKeyTargetSchema, {
    target:
      target.kind === 'server'
        ? { case: 'serverId', value: target.id }
        : { case: 'logicalClusterId', value: target.id },
  });
}

/** Converts the proto target into a {@link KeyTarget}; `undefined` when unset. */
export function fromTargetMessage(target: SSHKeyTarget | undefined): KeyTarget | undefined {
  switch (target?.target.case) {
    case 'serverId':
      return { kind: 'server', id: target.target.value };
    case 'logicalClusterId':
      return { kind: 'cluster', id: target.target.value };
    default:
      return undefined;
  }
}

/** Parameters of {@link SshKeysApi.createKey}. */
export interface CreateKeyParams {
  readonly name: string;
  /** Owning ZenitDeck user; empty for none. */
  readonly ownerUserId: string;
  /** One authorized_keys line without options. */
  readonly publicKey: string;
  /** Overrides the comment of the line; empty keeps it. */
  readonly comment: string;
  readonly expiresAt?: Date;
}

/** Parameters of {@link SshKeysApi.assignKey} and {@link SshKeysApi.unassignKey}. */
export interface AssignParams {
  readonly keyId: string;
  readonly target: KeyTarget;
  readonly unixUser: string;
}

/** Typed access to `zenitdeck.api.v1.SSHKeyLibraryService`. */
@Injectable({ providedIn: 'root' })
export class SshKeysApi {
  private readonly client = createClient(SSHKeyLibraryService, inject(CONNECT_TRANSPORT));

  /** Keys of the library; expired keys only with `includeExpired`. */
  async listKeys(includeExpired: boolean, signal?: AbortSignal): Promise<SSHKey[]> {
    return (await this.client.listKeys({ includeExpired, ownerUserId: '' }, { signal })).keys;
  }

  /** Adds a public key to the library. */
  async createKey(params: CreateKeyParams): Promise<SSHKey | undefined> {
    const res = await this.client.createKey({
      name: params.name,
      ownerUserId: params.ownerUserId,
      publicKey: params.publicKey,
      comment: params.comment,
      expiresAt: params.expiresAt ? timestampFromDate(params.expiresAt) : undefined,
    });
    return res.key;
  }

  /** Removes a key and all its assignments; returns the started sync jobs. */
  async deleteKey(id: string): Promise<string[]> {
    return (await this.client.deleteKey({ id, noSync: false })).jobIds;
  }

  /** Assignments, optionally filtered by key. */
  async listAssignments(keyId: string, signal?: AbortSignal): Promise<SSHKeyAssignment[]> {
    return (await this.client.listAssignments({ keyId, unixUser: '' }, { signal })).assignments;
  }

  /** Assigns a key; returns the sync job id (empty when auto sync is off). */
  async assignKey(params: AssignParams): Promise<string> {
    const res = await this.client.assignKey({
      keyId: params.keyId,
      target: toTargetMessage(params.target),
      unixUser: params.unixUser,
      noSync: false,
    });
    return res.jobId;
  }

  /** Removes an assignment; returns the sync job id (empty when auto sync is off). */
  async unassignKey(params: AssignParams): Promise<string> {
    const res = await this.client.unassignKey({
      keyId: params.keyId,
      target: toTargetMessage(params.target),
      unixUser: params.unixUser,
      noSync: false,
    });
    return res.jobId;
  }

  /** Pushes the effective keys to every server of `target`; returns the job id. */
  async sync(target: KeyTarget, unixUsers: readonly string[] = []): Promise<string> {
    const res = await this.client.sync({
      target: toTargetMessage(target),
      unixUsers: [...unixUsers],
    });
    return res.jobId;
  }
}
