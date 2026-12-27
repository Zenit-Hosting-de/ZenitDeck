import { create } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import {
  RolloutStatus,
  WatchRolloutResponseSchema,
  type Rollout,
  type WatchRolloutResponse,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { rolloutBackoff, RolloutWatch, type RolloutWatchDeps } from './rollout-watch';
import { testRollout } from './testing';

const CONFIG = { backoffInitialMs: 100, backoffMaxMs: 1000, pollMs: 50 };

function snapshot(rollout: Rollout): WatchRolloutResponse {
  return create(WatchRolloutResponseSchema, { rollout });
}

async function* stream(
  items: readonly (WatchRolloutResponse | Error)[],
  onOpen: () => void,
): AsyncIterable<WatchRolloutResponse> {
  onOpen();
  for (const item of items) {
    if (item instanceof Error) {
      throw item;
    }
    yield item;
  }
}

function deps(overrides: Partial<RolloutWatchDeps> = {}) {
  const sleeps: number[] = [];
  const d: RolloutWatchDeps & { sleeps: number[] } = {
    sleeps,
    getRollout: vi.fn(async () => testRollout()),
    watch: vi.fn(() => stream([], () => undefined)),
    sleep: vi.fn(async (ms: number) => {
      sleeps.push(ms);
    }),
    onUnauthenticated: vi.fn(),
    ...overrides,
  };
  return d;
}

const tick = () => new Promise((r) => setTimeout(r, 0));
async function until(check: () => boolean): Promise<void> {
  for (let i = 0; i < 50 && !check(); i++) {
    await tick();
  }
}

describe('rolloutBackoff', () => {
  it.each([
    [1, 100],
    [2, 200],
    [4, 800],
    [10, 1000],
  ])('failure %i waits %i ms', (failures, want) => {
    expect(rolloutBackoff(failures, CONFIG)).toBe(want);
  });
});

describe('RolloutWatch', () => {
  it('follows snapshots until the rollout is final', async () => {
    const d = deps({
      watch: (_id, { onOpen }) =>
        stream(
          [
            snapshot(testRollout({ stepsSucceeded: 1 })),
            snapshot(testRollout({ status: RolloutStatus.SUCCEEDED, stepsSucceeded: 2 })),
          ],
          onOpen,
        ),
    });
    const watch = new RolloutWatch(d, CONFIG);
    watch.start('ro-1');
    await until(() => watch.mode() === 'done');
    expect(watch.mode()).toBe('done');
    expect(watch.rollout()?.stepsSucceeded).toBe(2);
    expect(watch.finished()).toBe(true);
  });

  it('does not stream a rollout that is already final', async () => {
    const d = deps({ getRollout: async () => testRollout({ status: RolloutStatus.ABORTED }) });
    const watch = new RolloutWatch(d, CONFIG);
    watch.start('ro-1');
    await until(() => watch.mode() === 'done');
    expect(d.watch).not.toHaveBeenCalled();
  });

  it('reconnects with backoff after a broken stream', async () => {
    let calls = 0;
    const d = deps({
      watch: (_id, { onOpen }) => {
        calls++;
        return calls === 1
          ? stream([new ConnectError('reset', Code.Unavailable)], () => undefined)
          : stream([snapshot(testRollout({ status: RolloutStatus.FAILED, error: 'x' }))], onOpen);
      },
    });
    const watch = new RolloutWatch(d, CONFIG);
    watch.start('ro-1');
    await until(() => watch.mode() === 'done');
    expect(d.sleeps).toEqual([100]);
    expect(watch.rollout()?.status).toBe(RolloutStatus.FAILED);
  });

  it('polls when the panel cannot stream', async () => {
    let loads = 0;
    const d = deps({
      getRollout: async () =>
        testRollout({ status: ++loads >= 3 ? RolloutStatus.SUCCEEDED : RolloutStatus.RUNNING }),
      watch: () => stream([new ConnectError('no', Code.Unimplemented)], () => undefined),
    });
    const watch = new RolloutWatch(d, CONFIG);
    watch.start('ro-1');
    await until(() => watch.mode() === 'done');
    expect(loads).toBe(3);
    expect(d.sleeps).toEqual([50, 50]);
  });

  it('stops on a permanent error', async () => {
    const d = deps({
      getRollout: async () => {
        throw new ConnectError('gone', Code.NotFound);
      },
    });
    const watch = new RolloutWatch(d, CONFIG);
    watch.start('ro-1');
    await until(() => watch.mode() === 'failed');
    expect(watch.error()?.kind).toBe('notFound');
  });

  it('reports an expired session', async () => {
    const d = deps({
      getRollout: async () => {
        throw new ConnectError('no session', Code.Unauthenticated);
      },
    });
    const watch = new RolloutWatch(d, CONFIG);
    watch.start('ro-1');
    await until(() => watch.mode() === 'failed');
    expect(d.onUnauthenticated).toHaveBeenCalledTimes(1);
  });

  it('keeps known batches when an action answer has none', () => {
    const watch = new RolloutWatch(deps(), CONFIG);
    watch.start('ro-1');
    watch.apply(testRollout());
    watch.apply(testRollout({ status: RolloutStatus.PAUSED, batches: [] }));
    expect(watch.rollout()?.status).toBe(RolloutStatus.PAUSED);
    expect(watch.rollout()?.batches.length).toBe(2);
    watch.apply(testRollout({ id: 'other' }));
    expect(watch.rollout()?.id).toBe('ro-1');
    watch.stop();
  });

  it('aborts the active stream on stop, resets non-terminal mode, and preserves done/failed', async () => {
    let signal: AbortSignal | undefined;
    const d = deps({
      watch: (_id, opts) => {
        signal = opts.signal;
        return {
          // eslint-disable-next-line require-yield
          async *[Symbol.asyncIterator]() {
            opts.onOpen();
            await new Promise<void>((_, reject) => {
              opts.signal.addEventListener('abort', () => reject(new Error('aborted')));
            });
          },
        };
      },
    });
    const watch = new RolloutWatch(d, CONFIG);
    watch.start('ro-1');
    await until(() => watch.mode() === 'live');
    expect(signal?.aborted).toBe(false);

    watch.stop();
    expect(signal?.aborted).toBe(true);
    expect(watch.mode()).toBe('idle');
    expect(watch.retryInMs()).toBe(0);

    const doneWatch = new RolloutWatch(
      deps({
        getRollout: async () => testRollout({ id: 'ro-2', status: RolloutStatus.SUCCEEDED }),
      }),
      CONFIG,
    );
    doneWatch.start('ro-2');
    await until(() => doneWatch.mode() === 'done');
    doneWatch.stop();
    expect(doneWatch.mode()).toBe('done');
  });

  it('aborts the previous rollout watch when switching ids', async () => {
    const signals: Record<string, AbortSignal> = {};
    const d = deps({
      getRollout: async (id) => testRollout({ id, name: `name-${id}` }),
      watch: (id, opts) => {
        signals[id] = opts.signal;
        return {
          // eslint-disable-next-line require-yield
          async *[Symbol.asyncIterator]() {
            opts.onOpen();
            await new Promise<void>((_, reject) => {
              opts.signal.addEventListener('abort', () => reject(new Error('aborted')));
            });
          },
        };
      },
    });
    const watch = new RolloutWatch(d, CONFIG);
    watch.start('ro-1');
    await until(() => watch.mode() === 'live' && watch.rollout()?.id === 'ro-1');

    watch.start('ro-2');
    expect(signals['ro-1'].aborted).toBe(true);
    await until(() => watch.mode() === 'live' && watch.rollout()?.id === 'ro-2');
    expect(watch.rollout()?.name).toBe('name-ro-2');
    watch.stop();
  });

  it('falls through to watch after a transient getRollout failure and clears error on open', async () => {
    const d = deps({
      getRollout: async () => {
        throw new ConnectError('temp', Code.Unavailable);
      },
      watch: (_id, { onOpen }) =>
        stream(
          [
            create(WatchRolloutResponseSchema, {}),
            snapshot(testRollout({ status: RolloutStatus.SUCCEEDED })),
          ],
          onOpen,
        ),
    });
    const watch = new RolloutWatch(d, CONFIG);
    watch.start('ro-1');
    await until(() => watch.mode() === 'done');
    expect(watch.error()).toBeUndefined();
    expect(watch.rollout()?.status).toBe(RolloutStatus.SUCCEEDED);
  });

  it('reconnects after a clean stream EOF before reaching a final state', async () => {
    let calls = 0;
    const d = deps({
      watch: (_id, { onOpen }) => {
        calls++;
        return calls === 1
          ? stream([snapshot(testRollout({ status: RolloutStatus.RUNNING }))], onOpen)
          : stream([snapshot(testRollout({ status: RolloutStatus.SUCCEEDED }))], onOpen);
      },
    });
    const watch = new RolloutWatch(d, CONFIG);
    watch.start('ro-1');
    await until(() => watch.mode() === 'done');
    expect(calls).toBe(2);
    expect(d.sleeps).toEqual([100]);
  });

  it.each([
    ['permanent error in stream', Code.PermissionDenied, false],
    ['unauthenticated error in stream', Code.Unauthenticated, true],
  ])('stops on %s', async (_label, code, shouldExpire) => {
    const d = deps({
      watch: () => stream([new ConnectError('err', code)], () => undefined),
    });
    const watch = new RolloutWatch(d, CONFIG);
    watch.start('ro-1');
    await until(() => watch.mode() === 'failed');
    expect(d.onUnauthenticated).toHaveBeenCalledTimes(shouldExpire ? 1 : 0);
  });

  it('continues polling across transient errors and stops on unauthenticated or permanent errors', async () => {
    let loads = 0;
    let releaseFinal!: () => void;
    const finalGate = new Promise<void>((resolve) => {
      releaseFinal = resolve;
    });
    const transient = deps({
      getRollout: async () => {
        loads++;
        if (loads === 2) {
          throw new ConnectError('temp', Code.Unavailable);
        }
        if (loads >= 4) {
          await finalGate;
          return testRollout({ status: RolloutStatus.SUCCEEDED });
        }
        return testRollout({ status: RolloutStatus.RUNNING });
      },
      watch: () => stream([new ConnectError('no', Code.Unimplemented)], () => undefined),
    });
    const w1 = new RolloutWatch(transient, CONFIG);
    w1.start('ro-1');
    await until(() => loads >= 3);
    // load() does not clear errorState on success, so the transient error remains until finish().
    expect(w1.error()?.kind).toBe('offline');
    releaseFinal();
    await until(() => w1.mode() === 'done');
    expect(loads).toBe(4);
    expect(w1.error()).toBeUndefined();

    let pollLoads = 0;
    const unauth = deps({
      getRollout: async () => {
        pollLoads++;
        if (pollLoads >= 2) {
          throw new ConnectError('expired', Code.Unauthenticated);
        }
        return testRollout({ status: RolloutStatus.RUNNING });
      },
      watch: () => stream([new ConnectError('no', Code.Unimplemented)], () => undefined),
    });
    const w2 = new RolloutWatch(unauth, CONFIG);
    w2.start('ro-1');
    await until(() => w2.mode() === 'failed');
    expect(unauth.onUnauthenticated).toHaveBeenCalledTimes(1);

    let permLoads = 0;
    const permanent = deps({
      getRollout: async () => {
        permLoads++;
        if (permLoads >= 2) {
          throw new ConnectError('gone', Code.NotFound);
        }
        return testRollout({ status: RolloutStatus.RUNNING });
      },
      watch: () => stream([new ConnectError('no', Code.Unimplemented)], () => undefined),
    });
    const w3 = new RolloutWatch(permanent, CONFIG);
    w3.start('ro-1');
    await until(() => w3.mode() === 'failed');
    expect(w3.error()?.kind).toBe('notFound');
    expect(permanent.onUnauthenticated).not.toHaveBeenCalled();
  });
});
