import { create } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import type { MetricSample } from '../../../gen/zenitdeck/agent/v1/metrics_pb';
import { WatchLatestResponseSchema, type WatchLatestResponse } from '../../../gen/zenitdeck/api/v1/metrics_pb';
import { testSample } from '../../testing/fixtures';
import { LiveFeed, abortableSleep, backoffDelay, type FeedConfig, type FeedDeps } from './live-feed';

const CONFIG: FeedConfig = {
  watchBackoffInitialMs: 1000,
  watchBackoffMaxMs: 8000,
  watchFailuresBeforePolling: 3,
  pollIntervalMs: 15000,
  streamRetryMs: 60000,
};

const T0 = new Date('2026-12-07T12:00:00Z');
const at = (seconds: number) => new Date(T0.getTime() + seconds * 1000);
const msg = (serverId: string, sample: MetricSample): WatchLatestResponse =>
  create(WatchLatestResponseSchema, { serverId, sample });

/** One scripted stream attempt. */
interface Attempt {
  /** Answer with headers before the messages. */
  readonly open?: boolean;
  readonly messages?: readonly WatchLatestResponse[];
  /** Thrown after the messages; without it the stream ends normally. */
  readonly error?: ConnectError;
  /** Keep the stream open until the feed stops. */
  readonly hang?: boolean;
}

/** Fake dependencies with a virtual clock; `log` records every call in order. */
function fakeDeps(attempts: Attempt[], latest: () => Promise<ReadonlyMap<string, MetricSample>>) {
  const log: string[] = [];
  let clock = 0;
  const deps: FeedDeps = {
    watch: (ids, { signal, onOpen }) => {
      const attempt = attempts.shift() ?? { hang: true };
      log.push(`watch:${ids.join(',')}`);
      return (async function* () {
        if (attempt.open) {
          onOpen();
        }
        for (const m of attempt.messages ?? []) {
          yield m;
        }
        if (attempt.hang) {
          await new Promise((resolve) => signal.addEventListener('abort', resolve));
        }
        if (attempt.error) {
          throw attempt.error;
        }
      })();
    },
    getLatest: async () => {
      log.push('poll');
      return latest();
    },
    sleep: async (ms) => {
      log.push(`sleep:${ms}`);
      clock += ms;
    },
    now: () => clock,
    onUnauthenticated: () => log.push('unauthenticated'),
  };
  return { deps, log };
}

const unavailable = () => new ConnectError('down', Code.Unavailable);

describe('backoffDelay', () => {
  it.each([
    { failures: 0, want: 1000 },
    { failures: 1, want: 1000 },
    { failures: 2, want: 2000 },
    { failures: 3, want: 4000 },
    { failures: 4, want: 8000 },
    { failures: 10, want: 8000 },
  ])('waits $want ms after $failures failures', ({ failures, want }) => {
    expect(backoffDelay(failures, CONFIG)).toBe(want);
  });
});

describe('abortableSleep', () => {
  it('resolves early on abort', async () => {
    const controller = new AbortController();
    const done = abortableSleep(60_000, controller.signal);
    controller.abort();
    await expect(done).resolves.toBeUndefined();
  });
});

describe('LiveFeed', () => {
  it('streams samples and keeps only the newest per server', async () => {
    const { deps, log } = fakeDeps(
      [
        {
          open: true,
          messages: [msg('a', testSample(at(10))), msg('b', testSample(at(5))), msg('a', testSample(at(3)))],
          hang: true,
        },
      ],
      async () => new Map(),
    );
    const feed = new LiveFeed(deps, CONFIG);
    feed.start(['a', 'b']);
    await vi.waitFor(() => expect(feed.samples().size).toBe(2));
    expect(feed.mode()).toBe('live');
    expect(feed.samples().get('a')?.time).toEqual(testSample(at(10)).time);
    expect(log).toEqual(['watch:a,b']);
    feed.stop();
    expect(feed.mode()).toBe('stopped');
  });

  it.each<{ name: string; attempts: Attempt[]; wantLog: string[] }>([
    {
      name: 'reconnects with growing backoff after failures',
      attempts: [{ error: unavailable() }, { error: unavailable() }, { open: true, hang: true }],
      wantLog: ['watch:', 'sleep:1000', 'watch:', 'sleep:2000', 'watch:'],
    },
    {
      name: 'resets the backoff after a healthy stream ended',
      attempts: [{ error: unavailable() }, { error: unavailable() }, { open: true }, { hang: true, open: true }],
      wantLog: ['watch:', 'sleep:1000', 'watch:', 'sleep:2000', 'watch:', 'sleep:1000', 'watch:'],
    },
  ])('$name', async ({ attempts, wantLog }) => {
    const { deps, log } = fakeDeps(attempts, async () => new Map());
    const feed = new LiveFeed(deps, CONFIG);
    feed.start([]);
    await vi.waitFor(() => expect(feed.mode()).toBe('live'));
    await vi.waitFor(() => expect(log).toEqual(wantLog));
    feed.stop();
  });

  it('falls back to polling and retries the stream later', async () => {
    const { deps, log } = fakeDeps(
      [{ error: unavailable() }, { error: unavailable() }, { error: unavailable() }, { error: unavailable() }],
      async () => new Map([['a', testSample(at(1))]]),
    );
    const feed = new LiveFeed(deps, CONFIG);
    feed.start([]);
    // Three failed attempts, polls every 15 s until 60 s have passed, then the
    // stream again (fails), then polling again; the fifth attempt hangs.
    await vi.waitFor(() => expect(log.filter((l) => l === 'watch:').length).toBe(5));
    expect(feed.samples().get('a')).toBeDefined();
    expect(log.slice(0, 15)).toEqual([
      'watch:',
      'sleep:1000',
      'watch:',
      'sleep:2000',
      'watch:',
      'poll',
      'sleep:15000',
      'poll',
      'sleep:15000',
      'poll',
      'sleep:15000',
      'poll',
      'sleep:15000',
      'watch:',
      'poll',
    ]);
    feed.stop();
  });

  it('polls at once when the panel does not implement streaming', async () => {
    const { deps, log } = fakeDeps(
      [{ error: new ConnectError('nope', Code.Unimplemented) }],
      async () => new Map([['a', testSample(at(1))]]),
    );
    const feed = new LiveFeed(deps, CONFIG);
    feed.start([]);
    await vi.waitFor(() => expect(log.slice(0, 2)).toEqual(['watch:', 'poll']));
    await vi.waitFor(() => expect(feed.samples().size).toBe(1));
    expect(feed.mode()).toBe('polling');
    feed.stop();
  });

  it('reports polling errors and clears them on success', async () => {
    let calls = 0;
    let release!: () => void;
    const released = new Promise<void>((resolve) => (release = resolve));
    const { deps } = fakeDeps([{ error: new ConnectError('nope', Code.Unimplemented) }], async () => {
      calls++;
      if (calls === 1) {
        throw unavailable();
      }
      await released;
      return new Map([['a', testSample(at(1))]]);
    });
    const feed = new LiveFeed(deps, CONFIG);
    feed.start([]);
    await vi.waitFor(() => expect(feed.error()).toBeInstanceOf(ConnectError));
    release();
    await vi.waitFor(() => expect(feed.error()).toBeUndefined());
    expect(feed.samples().size).toBe(1);
    feed.stop();
  });

  it.each([
    { name: 'stream', attempts: [{ error: new ConnectError('expired', Code.Unauthenticated) }] },
    { name: 'polling', attempts: [{ error: new ConnectError('nope', Code.Unimplemented) }] },
  ])('stops when the session expired ($name)', async ({ attempts }) => {
    const { deps, log } = fakeDeps(attempts, async () => {
      throw new ConnectError('expired', Code.Unauthenticated);
    });
    const feed = new LiveFeed(deps, CONFIG);
    feed.start([]);
    await vi.waitFor(() => expect(log).toContain('unauthenticated'));
    expect(feed.mode()).toBe('stopped');
    expect(log.filter((l) => l === 'unauthenticated')).toHaveLength(1);
  });

  it('restarting clears the old values and watches the new servers', async () => {
    const { deps, log } = fakeDeps(
      [{ open: true, messages: [msg('a', testSample(at(1)))], hang: true }, { open: true, hang: true }],
      async () => new Map(),
    );
    const feed = new LiveFeed(deps, CONFIG);
    feed.start(['a']);
    await vi.waitFor(() => expect(feed.samples().size).toBe(1));
    feed.start(['b']);
    expect(feed.samples().size).toBe(0);
    await vi.waitFor(() => expect(log).toEqual(['watch:a', 'watch:b']));
    feed.stop();
  });
});
