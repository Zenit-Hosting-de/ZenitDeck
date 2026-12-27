import { Code, ConnectError } from '@connectrpc/connect';
import {
  AlertEventType,
  AlertState,
  type Alert,
  type AlertEvent,
} from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { AlertFeed, type AlertFeedConfig, type AlertFeedDeps } from './alert-feed';
import { testAlert, testEvent } from './testing';

const CONFIG: AlertFeedConfig = {
  watchBackoffInitialMs: 1000,
  watchBackoffMaxMs: 8000,
  watchFailuresBeforePolling: 3,
  pollIntervalMs: 15000,
  streamRetryMs: 60000,
  openLimit: 200,
  resolvedLimit: 10,
};

/** A server stream the test drives: push events, then end or fail it. */
class FakeStream {
  private readonly queue: (AlertEvent | Error | 'end')[] = [];
  private wake: (() => void) | undefined;

  push(item: AlertEvent | Error | 'end'): void {
    this.queue.push(item);
    this.wake?.();
  }

  async *iterate(signal: AbortSignal): AsyncIterable<AlertEvent> {
    while (!signal.aborted) {
      const item = this.queue.shift();
      if (item === undefined) {
        await new Promise<void>((resolve) => {
          this.wake = resolve;
          signal.addEventListener('abort', () => resolve(), { once: true });
        });
        continue;
      }
      if (item === 'end') {
        return;
      }
      if (item instanceof Error) {
        throw item;
      }
      yield item;
    }
  }
}

interface Harness {
  feed: AlertFeed;
  streams: FakeStream[];
  /** Per call: what the next stream attempt does before it opens. */
  failNext: (Error | undefined)[];
  listCalls: AlertState[][];
  sleeps: number[];
  firing: Alert[];
  resolved: Alert[];
  expired: () => number;
}

function setup(): Harness {
  const h: Partial<Harness> & { streams: FakeStream[]; failNext: (Error | undefined)[] } = {
    streams: [],
    failNext: [],
  };
  const listCalls: AlertState[][] = [];
  const sleeps: number[] = [];
  let expiredCount = 0;
  let now = 0;
  const harness = h as Harness;
  harness.firing = [testAlert({ id: 'a1' })];
  harness.resolved = [];
  const deps: AlertFeedDeps = {
    listAlerts: async (states) => {
      listCalls.push([...states]);
      return states.includes(AlertState.FIRING) ? harness.firing : harness.resolved;
    },
    watch: ({ signal, onOpen }) => {
      const failure = h.failNext.shift();
      if (failure) {
        return {
          // eslint-disable-next-line require-yield
          async *[Symbol.asyncIterator]() {
            throw failure;
          },
        };
      }
      const stream = new FakeStream();
      h.streams.push(stream);
      onOpen();
      return stream.iterate(signal);
    },
    sleep: async (ms) => {
      sleeps.push(ms);
      now += ms;
      await Promise.resolve();
    },
    now: () => now,
    onUnauthenticated: () => {
      expiredCount++;
    },
  };
  harness.feed = new AlertFeed(deps, CONFIG);
  harness.listCalls = listCalls;
  harness.sleeps = sleeps;
  harness.expired = () => expiredCount;
  return harness;
}

async function flush(times = 20): Promise<void> {
  for (let i = 0; i < times; i++) {
    await Promise.resolve();
  }
}

const openIds = (feed: AlertFeed) => feed.lists().open.map((a) => a.id);

describe('AlertFeed', () => {
  it('loads a snapshot once the stream is open and applies events', async () => {
    const h = setup();
    h.feed.start();
    await flush();
    expect(h.feed.mode()).toBe('live');
    expect(h.feed.loaded()).toBe(true);
    expect(openIds(h.feed)).toEqual(['a1']);
    expect(h.listCalls).toEqual([[AlertState.FIRING], [AlertState.RESOLVED]]);

    h.streams[0]?.push(testEvent(AlertEventType.FIRING, testAlert({ id: 'a2' })));
    await flush();
    expect(openIds(h.feed).sort()).toEqual(['a1', 'a2']);
    expect(h.feed.critical()).toBe(2);

    h.streams[0]?.push(
      testEvent(AlertEventType.RESOLVED, testAlert({ id: 'a1', state: AlertState.RESOLVED })),
    );
    await flush();
    expect(openIds(h.feed)).toEqual(['a2']);
    expect(h.feed.lists().resolved.map((a) => a.id)).toEqual(['a1']);
    h.feed.stop();
  });

  it('reconnects after the stream ends and reloads the snapshot', async () => {
    const h = setup();
    h.feed.start();
    await flush();
    h.firing = [testAlert({ id: 'b1' })];
    h.streams[0]?.push('end');
    await flush(40);
    expect(h.sleeps[0]).toBe(1000);
    expect(h.streams).toHaveLength(2);
    expect(openIds(h.feed)).toEqual(['b1']);
    expect(h.feed.mode()).toBe('live');
    h.feed.stop();
  });

  it('backs off exponentially and falls back to polling after repeated failures', async () => {
    const h = setup();
    const broken = new ConnectError('down', Code.Unavailable);
    h.failNext.push(broken, broken, broken);
    h.feed.start();
    await flush(60);
    expect(h.sleeps.slice(0, 3)).toEqual([1000, 2000, 15000]);
    expect(h.feed.loaded()).toBe(true);
    h.feed.stop();
    expect(h.feed.mode()).toBe('stopped');
  });

  it('polls at once when the panel does not implement streaming', async () => {
    const h = setup();
    h.failNext.push(new ConnectError('no', Code.Unimplemented));
    h.feed.start();
    await flush(20);
    expect(h.sleeps[0]).toBe(15000);
    expect(h.feed.loaded()).toBe(true);
    h.feed.stop();
  });

  it('stops and reports an expired session', async () => {
    const h = setup();
    h.failNext.push(new ConnectError('expired', Code.Unauthenticated));
    h.feed.start();
    await flush();
    expect(h.expired()).toBe(1);
    expect(h.feed.mode()).toBe('stopped');
    expect(h.feed.running).toBe(false);
  });

  it('takes over alerts returned by API calls', async () => {
    const h = setup();
    h.feed.start();
    await flush();
    h.feed.upsert(testAlert({ id: 'a1', acknowledgedBy: 'ada' }));
    expect(h.feed.lists().open[0]?.acknowledgedBy).toBe('ada');
    h.feed.stop();
  });

  it('queues events arriving before the initial snapshot completes and applies them after', async () => {
    let resolveSnapshot!: (alerts: Alert[]) => void;
    const h = setup();
    const deps: AlertFeedDeps = {
      listAlerts: (states) =>
        states.includes(AlertState.FIRING)
          ? new Promise<Alert[]>((resolve) => {
              resolveSnapshot = resolve;
            })
          : Promise.resolve([]),
      watch: ({ signal, onOpen }) => {
        const stream = new FakeStream();
        h.streams.push(stream);
        onOpen();
        return stream.iterate(signal);
      },
      sleep: async () => Promise.resolve(),
      now: () => 0,
      onUnauthenticated: () => undefined,
    };
    const feed = new AlertFeed(deps, CONFIG);
    feed.start();
    await flush();

    h.streams[0]?.push(testEvent(AlertEventType.FIRING, testAlert({ id: 'a2' })));
    await flush();
    expect(feed.loaded()).toBe(false);
    expect(openIds(feed)).toEqual([]);

    resolveSnapshot([testAlert({ id: 'a1' })]);
    await flush();
    expect(feed.loaded()).toBe(true);
    expect(openIds(feed).sort()).toEqual(['a1', 'a2']);
    feed.stop();
  });

  it('stores snapshot errors, clears them on reload, and expires on snapshot Unauthenticated', async () => {
    const expired = vi.fn();
    let behavior: 'fail' | 'ok' | 'unauth' = 'fail';
    const feed = new AlertFeed(
      {
        listAlerts: async () => {
          if (behavior === 'fail') {
            throw new ConnectError('db down', Code.Unavailable);
          }
          if (behavior === 'unauth') {
            throw new ConnectError('expired', Code.Unauthenticated);
          }
          return [testAlert({ id: 'a1' })];
        },
        // eslint-disable-next-line require-yield
        async *watch() {
          throw new ConnectError('no stream', Code.Unimplemented);
        },
        sleep: async (_ms, signal) => {
          await new Promise<void>((resolve) => {
            signal.addEventListener('abort', () => resolve(), { once: true });
          });
        },
        now: () => 0,
        onUnauthenticated: expired,
      },
      CONFIG,
    );
    feed.start();
    await flush();
    expect(feed.mode()).toBe('polling');
    expect(feed.error()).toBeInstanceOf(ConnectError);

    behavior = 'ok';
    await feed.reload();
    expect(feed.error()).toBeUndefined();
    expect(feed.loaded()).toBe(true);
    expect(openIds(feed)).toEqual(['a1']);

    behavior = 'unauth';
    await feed.reload();
    expect(expired).toHaveBeenCalledTimes(1);
    expect(feed.mode()).toBe('stopped');
    expect(feed.running).toBe(false);
  });

  it('clears retryAt when stopped during backoff sleep and retries the stream after streamRetryMs', async () => {
    const h = setup();
    const broken = new ConnectError('down', Code.Unavailable);
    h.failNext.push(broken, broken, broken);
    h.feed.start();
    await flush(80);
    // 1000 + 2000 (backoff) + 4 x 15000 (polling) advances clock past streamRetryMs (60000).
    expect(h.sleeps.slice(0, 3)).toEqual([1000, 2000, 15000]);
    expect(h.streams.length).toBeGreaterThanOrEqual(1);
    expect(h.feed.mode()).toBe('live');
    h.feed.stop();
    expect(h.feed.retryAt()).toBeUndefined();

    // Stop during reconnecting backoff clears retryAt.
    const h2 = setup();
    let releaseSleep!: () => void;
    const feed2 = new AlertFeed(
      {
        listAlerts: async () => [],
        // eslint-disable-next-line require-yield
        async *watch() {
          throw broken;
        },
        sleep: () =>
          new Promise<void>((resolve) => {
            releaseSleep = resolve;
          }),
        now: () => 100,
        onUnauthenticated: () => undefined,
      },
      CONFIG,
    );
    feed2.start();
    await flush();
    expect(feed2.mode()).toBe('reconnecting');
    expect(feed2.retryAt()).toBe(1100);
    feed2.stop();
    expect(feed2.mode()).toBe('stopped');
    expect(feed2.retryAt()).toBeUndefined();
    releaseSleep();
    await flush();
    h2.feed.stop();
  });

  it('replays queued events even after stop() aborts an in-flight snapshot (documents current bug)', async () => {
    let resolveSnapshot!: (alerts: Alert[]) => void;
    const stream = new FakeStream();
    const feed = new AlertFeed(
      {
        listAlerts: (states) =>
          states.includes(AlertState.FIRING)
            ? new Promise<Alert[]>((resolve) => {
                resolveSnapshot = resolve;
              })
            : Promise.resolve([]),
        watch: ({ signal, onOpen }) => {
          onOpen();
          return stream.iterate(signal);
        },
        sleep: async () => Promise.resolve(),
        now: () => 0,
        onUnauthenticated: () => undefined,
      },
      CONFIG,
    );
    feed.start();
    await flush();
    stream.push(testEvent(AlertEventType.FIRING, testAlert({ id: 'queued-after-stop' })));
    await flush();
    feed.stop();
    resolveSnapshot([]);
    await flush();
    expect(feed.mode()).toBe('stopped');
    expect(openIds(feed)).toEqual(['queued-after-stop']);
  });
});
