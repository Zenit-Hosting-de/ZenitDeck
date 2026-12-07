import { inject } from '@angular/core';
import { Router, type CanActivateFn } from '@angular/router';
import { Session } from './session';

/**
 * Lets only signed-in users through. Everyone else, and every failure to
 * reach the panel, ends on the login page with the requested address kept
 * in `?redirect=`.
 */
export const authGuard: CanActivateFn = async (_route, state) => {
  const session = inject(Session);
  const router = inject(Router);
  const signedIn = await session.check().catch(() => false);
  return signedIn ? true : router.createUrlTree(['/login'], { queryParams: { redirect: state.url } });
};

/** Keeps signed-in users away from the login page. */
export const guestGuard: CanActivateFn = async () => {
  const session = inject(Session);
  const router = inject(Router);
  try {
    return (await session.check()) ? router.createUrlTree(['/servers']) : true;
  } catch {
    return true;
  }
};
