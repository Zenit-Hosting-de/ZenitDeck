import { Code, ConnectError, createClient, createRouterTransport } from '@connectrpc/connect';
import { AuthService } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { unauthenticatedInterceptor } from './transport';

describe('unauthenticatedInterceptor', () => {
  function setup(code: Code | undefined) {
    const onUnauthenticated = vi.fn();
    const fail = () => {
      if (code !== undefined) {
        throw new ConnectError('nope', code);
      }
    };
    const transport = createRouterTransport(
      (router) => {
        router.service(AuthService, {
          me: () => {
            fail();
            return {};
          },
        });
        router.service(ServerService, {
          listServers: () => {
            fail();
            return { servers: [] };
          },
        });
      },
      {
        transport: {
          interceptors: [unauthenticatedInterceptor(onUnauthenticated, [AuthService.typeName])],
        },
      },
    );
    return {
      onUnauthenticated,
      auth: createClient(AuthService, transport),
      servers: createClient(ServerService, transport),
    };
  }

  it.each([
    { name: 'unauthenticated server call', code: Code.Unauthenticated, service: 'servers', reported: true },
    { name: 'other error', code: Code.NotFound, service: 'servers', reported: false },
    { name: 'success', code: undefined, service: 'servers', reported: false },
    { name: 'unauthenticated auth call', code: Code.Unauthenticated, service: 'auth', reported: false },
  ] as const)('$name', async ({ code, service, reported }) => {
    const ctx = setup(code);
    const call =
      service === 'auth' ? ctx.auth.me({}) : ctx.servers.listServers({ labels: {} });
    if (code === undefined) {
      await expect(call).resolves.toBeDefined();
    } else {
      await expect(call).rejects.toMatchObject({ code });
    }
    expect(ctx.onUnauthenticated).toHaveBeenCalledTimes(reported ? 1 : 0);
  });
});
