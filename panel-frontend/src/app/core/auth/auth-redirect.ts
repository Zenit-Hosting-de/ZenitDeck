import { Injectable, inject } from '@angular/core';
import { Router } from '@angular/router';
import { SessionStore } from './session-store';

/** Query parameter value that tells the login page why the user is there. */
export const REASON_EXPIRED = 'abgelaufen';

/**
 * Sends the user to the login page once the panel answers `Unauthenticated`,
 * keeping the current address so the login can return to it.
 */
@Injectable({ providedIn: 'root' })
export class AuthRedirect {
  private readonly router = inject(Router);
  private readonly store = inject(SessionStore);

  /** Clears the session and navigates to `/login?redirect=…&grund=abgelaufen`. */
  sessionExpired(): void {
    this.store.clear();
    const current = this.router.url;
    if (current === '/login' || current.startsWith('/login?')) {
      return;
    }
    void this.router.navigate(['/login'], {
      queryParams: { redirect: current, grund: REASON_EXPIRED },
    });
  }
}
