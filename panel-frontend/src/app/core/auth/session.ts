import { Injectable, inject } from '@angular/core';
import type { LoginResponse } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { AuthApi } from '../api/auth-api';
import { isUnauthenticated } from '../api/errors';
import { SessionStore } from './session-store';

/** Login flow and session state of the panel user. */
@Injectable({ providedIn: 'root' })
export class Session {
  private readonly api = inject(AuthApi);
  private readonly store = inject(SessionStore);
  private pending: Promise<boolean> | undefined;

  /** The signed-in user. */
  readonly user = this.store.user;
  /** True if the user may change servers (operator or higher). */
  readonly canWrite = this.store.canWrite;
  /** True if the user may run operator actions (operator or higher). */
  readonly canOperate = this.store.canOperate;
  /** True if the user has the admin role. */
  readonly isAdmin = this.store.isAdmin;

  /**
   * Resolves whether a session exists. The first call asks the panel (`Me`),
   * later calls answer from the store; concurrent calls share one request.
   * `Unauthenticated` resolves to `false`, every other error rejects.
   */
  check(): Promise<boolean> {
    if (this.store.signedIn()) {
      return Promise.resolve(true);
    }
    this.pending ??= this.api
      .me()
      .then((res) => {
        this.store.set(res.user);
        return res.user !== undefined;
      })
      .catch((err: unknown) => {
        if (isUnauthenticated(err)) {
          return false;
        }
        throw err;
      })
      .finally(() => {
        this.pending = undefined;
      });
    return this.pending;
  }

  /** First login step. `mfaRequired` tells whether the TOTP step follows. */
  login(username: string, password: string): Promise<LoginResponse> {
    return this.api.login(username, password);
  }

  /**
   * Second login step; stores the user on success. On a full session it
   * refreshes the time of the last second factor (step-up for actions that
   * need a fresh one).
   */
  async verifyTotp(code: string): Promise<void> {
    const res = await this.api.verifyTotp(code);
    this.store.set(res.user);
  }

  /** Ends the session on the panel and forgets the user locally in any case. */
  async logout(): Promise<void> {
    try {
      await this.api.logout();
    } finally {
      this.store.clear();
    }
  }
}
