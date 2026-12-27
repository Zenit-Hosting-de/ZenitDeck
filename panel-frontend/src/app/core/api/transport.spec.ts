import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createClient, createRouterTransport } from '@connectrpc/connect';
import { AuthService } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { MetricsService, WatchLatestResponseSchema } from '../../../gen/zenitdeck/api/v1/metrics_pb';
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

  function setupStream(options: {
    items?: readonly string[];
    code?: Code;
    ignoredServices?: readonly string[];
  }) {
    const onUnauthenticated = vi.fn();
    const transport = createRouterTransport(
      (router) => {
        router.service(MetricsService, {
          watchLatest: async function* () {
            for (const serverId of options.items ?? []) {
              yield create(WatchLatestResponseSchema, { serverId });
            }
            if (options.code !== undefined) {
              throw new ConnectError('stream failed', options.code);
            }
          },
        });
      },
      {
        transport: {
          interceptors: [
            unauthenticatedInterceptor(
              onUnauthenticated,
              options.ignoredServices ?? [AuthService.typeName],
            ),
          ],
        },
      },
    );
    return {
      onUnauthenticated,
      metrics: createClient(MetricsService, transport),
    };
  }

  it.each([
    {
      name: 'mid-stream Unauthenticated after yielding messages',
      items: ['srv-1', 'srv-2'],
      code: Code.Unauthenticated,
      ignoredServices: [AuthService.typeName],
      reported: 1,
    },
    {
      name: 'immediate stream Unauthenticated before any message',
      items: [],
      code: Code.Unauthenticated,
      ignoredServices: [AuthService.typeName],
      reported: 1,
    },
    {
      name: 'mid-stream non-auth error',
      items: ['srv-1'],
      code: Code.Unavailable,
      ignoredServices: [AuthService.typeName],
      reported: 0,
    },
    {
      name: 'mid-stream Unauthenticated on ignored service',
      items: ['srv-1'],
      code: Code.Unauthenticated,
      ignoredServices: [MetricsService.typeName],
      reported: 0,
    },
    {
      name: 'successful stream completion',
      items: ['srv-1', 'srv-2'],
      code: undefined,
      ignoredServices: [AuthService.typeName],
      reported: 0,
    },
  ])('server stream: $name', async ({ items, code, ignoredServices, reported }) => {
    const ctx = setupStream({ items, code, ignoredServices });
    const received: string[] = [];
    const consume = async () => {
      for await (const msg of ctx.metrics.watchLatest({ serverIds: [] })) {
        received.push(msg.serverId);
      }
    };
    if (code === undefined) {
      await expect(consume()).resolves.toBeUndefined();
    } else {
      await expect(consume()).rejects.toMatchObject({ code });
    }
    expect(received).toEqual(items);
    expect(ctx.onUnauthenticated).toHaveBeenCalledTimes(reported);
  });

  it('closes the underlying stream cleanly when the consumer breaks early', async () => {
    const onUnauthenticated = vi.fn();
    let returned = false;
    const source = {
      async *[Symbol.asyncIterator]() {
        try {
          yield create(WatchLatestResponseSchema, { serverId: 'srv-1' });
          yield create(WatchLatestResponseSchema, { serverId: 'srv-2' });
          throw new ConnectError('stream failed', Code.Unauthenticated);
        } finally {
          returned = true;
        }
      },
    };
    const interceptor = unauthenticatedInterceptor(onUnauthenticated, [AuthService.typeName]);
    const wrapped = interceptor(async () => ({
      stream: true,
      service: MetricsService,
      method: MetricsService.method.watchLatest,
      header: new Headers(),
      trailer: new Headers(),
      message: source,
    }));
    const res = await wrapped({
      stream: true,
      service: MetricsService,
      method: MetricsService.method.watchLatest,
      url: 'https://in-memory/watch',
      init: {},
      signal: new AbortController().signal,
      header: new Headers(),
      contextValues: { get: vi.fn(), set: vi.fn(), delete: vi.fn() } as never,
      message: (async function* () {
        yield { serverIds: [] };
      })(),
    } as never);
    expect(res.stream).toBe(true);
    const received: string[] = [];
    if (res.stream) {
      for await (const msg of res.message) {
        received.push((msg as unknown as { serverId: string }).serverId);
        break;
      }
    }
    expect(received).toEqual(['srv-1']);
    expect(onUnauthenticated).not.toHaveBeenCalled();
    expect(returned).toBe(true);
  });
});
