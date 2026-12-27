import { Injectable, inject } from '@angular/core';
import { Router } from '@angular/router';
import { SessionStore } from './session-store';

/** Query parameter value that tells the login page why the user is there. */
export const REASON_EXPIRED = 'abgelaufen';

/** True if `url` already points to the login page (with optional query, fragment, or subpath). */
function isLoginUrl(url: string): boolean {
  return (
    url === '/login' ||
    url.startsWith('/login?') ||
    url.startsWith('/login#') ||
    url.startsWith('/login/')
  );
}

/**
 * Sends the user to the login page once the panel answers `Unauthenticated`,
 * keeping the current address so the login can return to it.
 */
@Injectable({ providedIn: 'root' })
export class AuthRedirect {
  private readonly router = inject(Router);
  private readonly store = inject(SessionStore);
  private navigating = false;

  /** Clears the session and navigates to `/login?redirect=…&grund=abgelaufen`. */
  sessionExpired(): void {
    this.store.clear();
    const current = this.router.url;
    if (this.navigating || isLoginUrl(current) || this.isNavigatingToLogin()) {
      return;
    }
    this.navigating = true;
    let navigation: Promise<boolean>;
    try {
      navigation = Promise.resolve(
        this.router.navigate(['/login'], {
          queryParams: { redirect: current, grund: REASON_EXPIRED },
        }),
      );
    } catch {
      this.navigating = false;
      return;
    }
    void navigation
      .catch(() => false)
      .finally(() => {
        this.navigating = false;
      });
  }

  private isNavigatingToLogin(): boolean {
    const nav = this.router.currentNavigation();
    if (!nav) {
      return false;
    }
    const target = nav.finalUrl ?? nav.extractedUrl;
    return isLoginUrl(this.router.serializeUrl(target));
  }
}
