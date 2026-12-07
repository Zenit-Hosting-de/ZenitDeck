import { InjectionToken, inject } from '@angular/core';
import type { Interceptor, Transport } from '@connectrpc/connect';
import { createConnectTransport } from '@connectrpc/connect-web';
import { AuthService } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { AuthRedirect } from '../auth/auth-redirect';
import { isUnauthenticated } from './errors';

/**
 * Interceptor that reports `Unauthenticated` errors of unary calls, so the
 * application can send the user back to the login page when the session
 * expired. Calls of the services in `ignoredServices` (the login flow itself)
 * are passed through unchanged, because there the error is the expected answer.
 */
export function unauthenticatedInterceptor(
  onUnauthenticated: () => void,
  ignoredServices: readonly string[],
): Interceptor {
  return (next) => async (req) => {
    try {
      return await next(req);
    } catch (err) {
      if (!ignoredServices.includes(req.service.typeName) && isUnauthenticated(err)) {
        onUnauthenticated();
      }
      throw err;
    }
  };
}

/**
 * Creates the Connect transport for the panel API. The panel serves the
 * frontend and the API from the same origin; the session travels in an
 * HttpOnly cookie, so every request is sent with `credentials: 'same-origin'`.
 */
export function createPanelTransport(
  baseUrl: string,
  interceptors: Interceptor[] = [],
): Transport {
  return createConnectTransport({
    baseUrl,
    interceptors,
    fetch: (input, init) => globalThis.fetch(input, { ...init, credentials: 'same-origin' }),
  });
}

/** The transport every API client of the application uses. */
export const CONNECT_TRANSPORT = new InjectionToken<Transport>('CONNECT_TRANSPORT', {
  providedIn: 'root',
  factory: () => {
    const redirect = inject(AuthRedirect);
    return createPanelTransport(window.location.origin, [
      unauthenticatedInterceptor(() => redirect.sessionExpired(), [AuthService.typeName]),
    ]);
  },
});
