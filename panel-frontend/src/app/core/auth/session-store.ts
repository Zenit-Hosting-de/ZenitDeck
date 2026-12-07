import { Injectable, computed, signal } from '@angular/core';
import { Role, type User } from '../../../gen/zenitdeck/api/v1/auth_pb';

/**
 * Holds the user of the current session. Pure state without API access, so
 * the transport interceptor can clear it without a dependency cycle.
 */
@Injectable({ providedIn: 'root' })
export class SessionStore {
  private readonly current = signal<User | undefined>(undefined);

  /** The signed-in user, `undefined` while nobody is signed in. */
  readonly user = this.current.asReadonly();

  /** True while a user is signed in. */
  readonly signedIn = computed(() => this.current() !== undefined);

  /** Role of the signed-in user; `UNSPECIFIED` while nobody is signed in. */
  private readonly role = computed(() => this.current()?.role ?? Role.UNSPECIFIED);

  /**
   * True if the role may run operator actions (operator and admin): ping,
   * labels, enrollment tokens. Mirrors the minimum roles of the panel policy.
   */
  readonly canOperate = computed(() => this.role() >= Role.OPERATOR);

  /** Same as {@link canOperate}; kept for pages that ask whether the user may change servers. */
  readonly canWrite = this.canOperate;

  /** True if the role may run admin-only actions such as deleting a server. */
  readonly isAdmin = computed(() => this.role() >= Role.ADMIN);

  /** Stores the signed-in user. */
  set(user: User | undefined): void {
    this.current.set(user);
  }

  /** Forgets the user, for logout and expired sessions. */
  clear(): void {
    this.current.set(undefined);
  }
}
