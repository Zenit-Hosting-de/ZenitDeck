import { TestBed } from '@angular/core/testing';
import { Component } from '@angular/core';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  K8sHealthState,
  K8sMonitoringService,
  WatchK8sClusterHealthResponseSchema,
  type K8sClusterHealth,
  type WatchK8sClusterHealthResponse,
} from '../../../gen/zenitdeck/api/v1/k8smonitoring_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import {
  HealthWatch,
  healthBackoff,
  injectHealthWatch,
  type HealthWatchConfig,
  type HealthWatchDeps,
} from './health-watch';
import {
  DEFAULT_K8S_MONITORING_SETTINGS,
  K8S_MONITORING_SETTINGS,
} from './k8s-monitoring-settings';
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
  streams: { messages: K8sClusterHealth[]; error?: ConnectError; hang?: boolean; skipOpen?: boolean }[];
  get?: () => Promise<K8sClusterHealth>;
}

function deps(script: Script) {
  const sleeps: number[] = [];
  const signals: AbortSignal[] = [];
  let attempt = 0;
  let time = 0;
  const unauth = vi.fn();
  const d: HealthWatchDeps = {
    async *watch(_id, { signal, onOpen }) {
      signals.push(signal);
      const s = script.streams[attempt++] ?? { messages: [], hang: true };
      if (!s.skipOpen) {
        onOpen();
      }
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
  return { d, sleeps, signals, unauth, attempts: () => attempt };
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
  afterEach(() => TestBed.resetTestingModule());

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

  it('falls back to polling after watchFailuresBeforePolling unopened failures and retries stream later', async () => {
    const { d, sleeps, attempts } = deps({
      streams: [
        { messages: [], skipOpen: true, error: new ConnectError('down', Code.Unavailable) },
        { messages: [], skipOpen: true, error: new ConnectError('down', Code.Unavailable) },
        { messages: [testHealth({ problemsTotal: 0 })], hang: true },
      ],
    });
    const w = new HealthWatch(d, { ...config, streamRetryMs: 12000 });
    w.start('k1');
    await flush(60);

    expect(attempts()).toBe(3);
    // 1st failure backoff 1000, then polling for 5000 + 5000 + remaining 2000 = 12000 (streamRetryMs)
    expect(sleeps).toEqual([1000, 5000, 5000, 2000]);
    expect(w.mode()).toBe('live');
    expect(w.health()?.problemsTotal).toBe(0);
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

  it('keeps polling across transient get errors and clears error on recovery', async () => {
    let polls = 0;
    const { d } = deps({
      streams: [{ messages: [], error: new ConnectError('no', Code.Unimplemented) }],
      get: async () => {
        polls++;
        if (polls === 1) {
          throw new ConnectError('timeout', Code.DeadlineExceeded);
        }
        return testHealth({ state: K8sHealthState.HEALTHY });
      },
    });
    const w = new HealthWatch(d, config);
    w.start('k1');
    await flush(40);
    expect(polls).toBeGreaterThanOrEqual(2);
    expect(w.error()).toBeUndefined();
    expect(w.health()?.state).toBe(K8sHealthState.HEALTHY);
    w.stop();
  });

  it('stops polling when get returns a fatal error', async () => {
    const { d, unauth } = deps({
      streams: [{ messages: [], error: new ConnectError('no', Code.Unimplemented) }],
      get: async () => {
        throw new ConnectError('expired', Code.Unauthenticated);
      },
    });
    const w = new HealthWatch(d, config);
    w.start('k1');
    await flush(30);
    expect(w.mode()).toBe('stopped');
    expect(unauth).toHaveBeenCalledTimes(1);
  });

  it('aborts the previous stream and resets state when start is called again', async () => {
    const { d, signals } = deps({
      streams: [
        { messages: [testHealth({ clusterId: 'k1' })], hang: true },
        { messages: [], hang: true },
      ],
    });
    const w = new HealthWatch(d, config);
    w.start('k1');
    await flush();
    expect(w.health()?.clusterId).toBe('k1');

    w.start('k2');
    expect(signals[0].aborted).toBe(true);
    expect(w.health()).toBeUndefined();
    await flush();
    expect(w.mode()).toBe('live');
    w.stop();
    expect(signals[1].aborted).toBe(true);
  });

  it.each([
    ['unauthenticated', Code.Unauthenticated, 1],
    ['forbidden', Code.PermissionDenied, 0],
    ['not found', Code.NotFound, 0],
    ['invalid argument', Code.InvalidArgument, 0],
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

  it('injectHealthWatch stops on destroy and redirects on Unauthenticated', async () => {
    @Component({ template: '' })
    class Host {
      readonly watch = injectHealthWatch();
    }
    const redirect = { sessionExpired: vi.fn() };
    const transport = createRouterTransport((router) =>
      router.service(K8sMonitoringService, {
        async *watchClusterHealth() {
          yield { health: testHealth() };
          throw new ConnectError('expired', Code.Unauthenticated);
        },
      }),
    );
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: AuthRedirect, useValue: redirect },
        { provide: K8S_MONITORING_SETTINGS, useValue: DEFAULT_K8S_MONITORING_SETTINGS },
      ],
    });
    const fixture = TestBed.createComponent(Host);
    fixture.componentInstance.watch.start('k1');
    await flush(40);
    await new Promise((r) => setTimeout(r, 10));
    expect(redirect.sessionExpired).toHaveBeenCalledTimes(1);
    fixture.destroy();
    expect(fixture.componentInstance.watch.mode()).toBe('stopped');
  });
});
