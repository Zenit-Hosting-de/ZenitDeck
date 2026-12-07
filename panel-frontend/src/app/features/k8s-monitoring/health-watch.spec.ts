import { create } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import {
  K8sHealthState,
  WatchK8sClusterHealthResponseSchema,
  type K8sClusterHealth,
  type WatchK8sClusterHealthResponse,
} from '../../../gen/zenitdeck/api/v1/k8smonitoring_pb';
import {
  HealthWatch,
  healthBackoff,
  type HealthWatchConfig,
  type HealthWatchDeps,
} from './health-watch';
import { testHealth } from './testing';

const config: HealthWatchConfig = {
  watchBackoffInitialMs: 1000,
  watchBackoffMaxMs: 8000,
  watchFailuresBeforePolling: 2,
  pollIntervalMs: 5000,
  streamRetryMs: 60000,
};

const msg = (h: K8sClusterHealth): WatchK8sClusterHealthResponse =>
  create(WatchK8sClusterHealthResponseSchema, { health: h });

/** Lets queued promises run. */
const flush = async (n = 10) => {
  for (let i = 0; i < n; i++) {
    await Promise.resolve();
  }
};

interface Script {
  /** One entry per stream attempt: messages, then an error or a hang. */
  streams: { messages: K8sClusterHealth[]; error?: ConnectError; hang?: boolean }[];
  get?: () => Promise<K8sClusterHealth>;
}

function deps(script: Script) {
  const sleeps: number[] = [];
  let attempt = 0;
  let time = 0;
  const unauth = vi.fn();
  const d: HealthWatchDeps = {
    async *watch(_id, { signal, onOpen }) {
      const s = script.streams[attempt++] ?? { messages: [], hang: true };
      onOpen();
      for (const m of s.messages) {
        yield msg(m);
      }
      if (s.error) {
        throw s.error;
      }
      if (s.hang) {
        await new Promise((resolve) => signal.addEventListener('abort', resolve));
      }
    },
    get: () =>
      script.get ? script.get() : Promise.resolve(testHealth({ state: K8sHealthState.HEALTHY })),
    sleep: async (ms) => {
      sleeps.push(ms);
      time += ms;
      await Promise.resolve();
    },
    now: () => time,
    onUnauthenticated: unauth,
  };
  return { d, sleeps, unauth, attempts: () => attempt };
}

describe('healthBackoff', () => {
  it.each([
    [1, 1000],
    [2, 2000],
    [3, 4000],
    [10, 8000],
  ])('failure %s → %s ms', (n, ms) => expect(healthBackoff(n, config)).toBe(ms));
});

describe('HealthWatch', () => {
  it('shows streamed health and stays live', async () => {
    const { d } = deps({
      streams: [{ messages: [testHealth(), testHealth({ problemsTotal: 0 })], hang: true }],
    });
    const w = new HealthWatch(d, config);
    w.start('k1');
    await flush();
    expect(w.mode()).toBe('live');
    expect(w.health()?.problemsTotal).toBe(0);
    w.stop();
    expect(w.mode()).toBe('stopped');
  });

  it('reconnects after a broken stream', async () => {
    const { d, sleeps, attempts } = deps({
      streams: [
        { messages: [testHealth()], error: new ConnectError('gone', Code.Unavailable) },
        { messages: [], hang: true },
      ],
    });
    const w = new HealthWatch(d, config);
    w.start('k1');
    await flush(30);
    expect(attempts()).toBe(2);
    expect(sleeps).toEqual([1000]);
    expect(w.mode()).toBe('live');
    w.stop();
  });

  it('polls when streaming is not implemented', async () => {
    const { d, attempts } = deps({
      streams: [{ messages: [], error: new ConnectError('no', Code.Unimplemented) }],
    });
    const w = new HealthWatch(d, config);
    w.start('k1');
    await flush(30);
    expect(attempts()).toBe(1);
    expect(w.health()?.state).toBe(K8sHealthState.HEALTHY);
    w.stop();
  });

  it.each([
    ['unauthenticated', Code.Unauthenticated, 1],
    ['forbidden', Code.PermissionDenied, 0],
    ['not found', Code.NotFound, 0],
  ])('stops on %s', async (_n, code, unauthCalls) => {
    const { d, unauth, attempts } = deps({
      streams: [{ messages: [], error: new ConnectError('x', code) }],
    });
    const w = new HealthWatch(d, config);
    w.start('k1');
    await flush(30);
    expect(w.mode()).toBe('stopped');
    expect(attempts()).toBe(1);
    expect(unauth).toHaveBeenCalledTimes(unauthCalls);
    expect(w.error() !== undefined).toBe(unauthCalls === 0);
  });
});
