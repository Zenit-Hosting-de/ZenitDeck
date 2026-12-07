import { Code, ConnectError } from '@connectrpc/connect';
import { ProvRunStatus, type ProvRun } from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { RunWatch, type RunWatchDeps } from './run-watch';
import { testRun } from './testing';

/** Answers getRun from a script; sleep resolves at once. */
function deps(script: (ProvRun | Error)[]) {
  const calls: string[] = [];
  let expired = 0;
  const d: RunWatchDeps = {
    getRun: async (id) => {
      calls.push(id);
      const next = script.length > 1 ? script.shift()! : script[0];
      if (next instanceof Error) {
        throw next;
      }
      return next;
    },
    sleep: () => Promise.resolve(),
    onUnauthenticated: () => expired++,
  };
  return { d, calls, expired: () => expired };
}

async function settle(watch: RunWatch, until: () => boolean): Promise<void> {
  for (let i = 0; i < 100 && !until(); i++) {
    await new Promise((r) => setTimeout(r, 0));
  }
}

describe('RunWatch', () => {
  it('polls until the run is final', async () => {
    const { d, calls } = deps([
      testRun({ status: ProvRunStatus.QUEUED }),
      testRun({ status: ProvRunStatus.RUNNING, currentBatch: 2 }),
      testRun({ status: ProvRunStatus.SUCCEEDED }),
    ]);
    const w = new RunWatch(d, 1000);
    w.start('run-1');
    expect(w.loading()).toBe(true);
    await settle(w, () => w.finished());
    expect(w.run()?.status).toBe(ProvRunStatus.SUCCEEDED);
    expect(calls).toEqual(['run-1', 'run-1', 'run-1']);
    expect(w.loading()).toBe(false);
  });

  it('shows the initial run right away', () => {
    const { d } = deps([testRun()]);
    const w = new RunWatch(d, 1000);
    const initial = testRun({ status: ProvRunStatus.QUEUED });
    w.start('run-1', initial);
    expect(w.run()).toBe(initial);
    expect(w.loading()).toBe(false);
    w.stop();
  });

  it('keeps polling after a transient error', async () => {
    const { d } = deps([
      new ConnectError('down', Code.Unavailable),
      testRun({ status: ProvRunStatus.FAILED }),
    ]);
    const w = new RunWatch(d, 1000);
    w.start('run-1');
    await settle(w, () => w.finished());
    expect(w.run()?.status).toBe(ProvRunStatus.FAILED);
    expect(w.error()).toBeUndefined();
  });

  it('stops on a permanent error', async () => {
    const { d, calls } = deps([new ConnectError('gone', Code.NotFound)]);
    const w = new RunWatch(d, 1000);
    w.start('run-1');
    await settle(w, () => w.stopped());
    expect(w.error()?.kind).toBe('notFound');
    expect(calls.length).toBe(1);
  });

  it('reports an expired session once', async () => {
    const { d, expired } = deps([new ConnectError('session', Code.Unauthenticated)]);
    const w = new RunWatch(d, 1000);
    w.start('run-1');
    await settle(w, () => expired() > 0);
    expect(expired()).toBe(1);
  });
});
