import type { Page, Route } from '@playwright/test';

/** Handler for one Connect method: returns the JSON response body or a Connect error. */
export type ConnectHandler = (body: unknown) => unknown;

/** A Connect error answer, in the JSON form of the Connect protocol. */
export class ConnectFailure {
  constructor(
    readonly code: string,
    readonly message: string,
    readonly status: number,
  ) {}
}

/**
 * Mocks Connect unary calls of the panel API. `handlers` maps
 * "Service/Method" (e.g. "AuthService/Login") to a handler; unknown methods
 * answer "unimplemented".
 */
export async function mockConnect(page: Page, handlers: Record<string, ConnectHandler>): Promise<void> {
  await page.route('**/zenitdeck.api.v1.*/*', async (route: Route) => {
    const url = new URL(route.request().url());
    const method = url.pathname.replace(/^\/zenitdeck\.api\.v1\./, '');
    const handler = handlers[method];
    const result = handler
      ? handler(route.request().postDataJSON())
      : new ConnectFailure('unimplemented', `no mock for ${method}`, 501);
    if (result instanceof ConnectFailure) {
      await route.fulfill({
        status: result.status,
        contentType: 'application/json',
        body: JSON.stringify({ code: result.code, message: result.message }),
      });
      return;
    }
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(result) });
  });
}
