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
});
