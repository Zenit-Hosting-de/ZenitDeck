import { InjectionToken, inject } from '@angular/core';
import type { Interceptor, Transport } from '@connectrpc/connect';
import { createConnectTransport } from '@connectrpc/connect-web';
import { AuthService } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { AuthRedirect } from '../auth/auth-redirect';
import { isUnauthenticated } from './errors';

/**
 * Interceptor that reports `Unauthenticated` errors of unary and streaming
 * calls (including errors raised mid-stream), so the application can send the
 * user back to the login page when the session expired. Calls of the services
 * in `ignoredServices` (the login flow itself) are passed through unchanged,
 * because there the error is the expected answer.
 */
export function unauthenticatedInterceptor(
  onUnauthenticated: () => void,
  ignoredServices: readonly string[],
): Interceptor {
  return (next) => async (req) => {
    const ignored = ignoredServices.includes(req.service.typeName);
    const reportIfUnauthenticated = (err: unknown): void => {
      if (!ignored && isUnauthenticated(err)) {
        onUnauthenticated();
      }
    };
    let res: Awaited<ReturnType<typeof next>>;
    try {
      res = await next(req);
    } catch (err) {
      reportIfUnauthenticated(err);
      throw err;
    }
    if (!res.stream || ignored) {
      return res;
    }
    const source = res.message;
    const message: typeof source = {
      async *[Symbol.asyncIterator]() {
        try {
          for await (const item of source) {
            yield item;
          }
        } catch (err) {
          reportIfUnauthenticated(err);
          throw err;
        }
      },
    };
    return { ...res, message };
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
