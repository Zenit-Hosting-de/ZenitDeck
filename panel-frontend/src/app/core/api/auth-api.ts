import { Injectable, inject } from '@angular/core';
import { createClient } from '@connectrpc/connect';
import {
  AuthService,
  type LoginResponse,
  type MeResponse,
  type VerifyTotpResponse,
} from '../../../gen/zenitdeck/api/v1/auth_pb';
import { CONNECT_TRANSPORT } from './transport';

/** Typed access to `zenitdeck.api.v1.AuthService`. */
@Injectable({ providedIn: 'root' })
export class AuthApi {
  private readonly client = createClient(AuthService, inject(CONNECT_TRANSPORT));

  /** First login step: username and password. */
  login(username: string, password: string): Promise<LoginResponse> {
    return this.client.login({ username, password });
  }

  /** Second login step: the TOTP code. Completes the session. */
  verifyTotp(code: string): Promise<VerifyTotpResponse> {
    return this.client.verifyTotp({ code });
  }

  /** Ends the current session. */
  async logout(): Promise<void> {
    await this.client.logout({});
  }

  /** Returns the user of the current session; fails with `Unauthenticated` without one. */
  me(): Promise<MeResponse> {
    return this.client.me({});
  }
}
