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

  /** True if the role of the user may change servers (operator and admin). */
  readonly canWrite = computed(() => (this.current()?.role ?? Role.UNSPECIFIED) >= Role.OPERATOR);

  /** Stores the signed-in user. */
  set(user: User | undefined): void {
    this.current.set(user);
  }

  /** Forgets the user, for logout and expired sessions. */
  clear(): void {
    this.current.set(undefined);
  }
}
