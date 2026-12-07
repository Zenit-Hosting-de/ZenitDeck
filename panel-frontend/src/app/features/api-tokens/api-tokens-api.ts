import { Injectable, inject } from '@angular/core';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { createClient } from '@connectrpc/connect';
import type { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  APITokenService,
  type APIToken,
  type CreateAPITokenResponse,
} from '../../../gen/zenitdeck/api/v1/tokens_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** Parameters of {@link ApiTokensApi.create}. */
export interface CreateTokenParams {
  readonly name: string;
  readonly role: Role;
  readonly expiresAt: Date;
  readonly dangerous: boolean;
}

/** Filter of {@link ApiTokensApi.list}. */
export interface ListTokensParams {
  /** Admins only: tokens of every user. */
  readonly allUsers: boolean;
  /** Also revoked and expired tokens. */
  readonly includeEnded: boolean;
}

/** Thin wrapper around APITokenService (proto/zenitdeck/api/v1/tokens.proto). */
@Injectable({ providedIn: 'root' })
export class ApiTokensApi {
  private readonly client = createClient(APITokenService, inject(CONNECT_TRANSPORT));

  async list(params: ListTokensParams, signal?: AbortSignal): Promise<APIToken[]> {
    const res = await this.client.listTokens(
      { allUsers: params.allUsers, includeEnded: params.includeEnded },
      { signal },
    );
    return res.tokens;
  }

  /** Creates a token; the response carries the secret, which is shown once. */
  create(params: CreateTokenParams): Promise<CreateAPITokenResponse> {
    return this.client.createToken({
      name: params.name,
      role: params.role,
      expiresAt: timestampFromDate(params.expiresAt),
      dangerous: params.dangerous,
    });
  }

  async revoke(id: string): Promise<APIToken | undefined> {
    const res = await this.client.revokeToken({ id });
    return res.token;
  }
}
