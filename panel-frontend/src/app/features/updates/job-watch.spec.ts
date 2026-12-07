import { Code, ConnectError } from '@connectrpc/connect';
import {
  JobEventKind,
  JobState,
  type Job,
  type JobEvent,
} from '../../../gen/zenitdeck/api/v1/updates_pb';
import { JobWatch, watchBackoff, type JobWatchConfig, type JobWatchDeps } from './job-watch';
import { testEvent, testJob } from './testing';

const CONFIG: JobWatchConfig = {
  maxLines: 100,
  watchBackoffInitialMs: 1000,
  watchBackoffMaxMs: 4000,
  activeJobPollMs: 5000,
};

/** One scripted stream attempt. */
interface Attempt {
  readonly open?: boolean;
  readonly events?: readonly JobEvent[];
  /** Thrown after the events; without it the stream ends normally. */
  readonly error?: ConnectError;
  /** Keep the stream open until the watch stops. */
  readonly hang?: boolean;
}

function fakeDeps(attempts: Attempt[], jobs: (Job | ConnectError)[]) {
  const log: string[] = [];
  const sleeps: number[] = [];
  const deps: JobWatchDeps = {
    getJob: async (id) => {
      log.push(`get:${id}`);
      const next = jobs.length > 1 ? jobs.shift()! : jobs[0];
      if (next instanceof ConnectError) {
        throw next;
      }
      return next;
    },
    watch: (id, afterSeq, { signal, onOpen }) => {
      log.push(`watch:${id}:${afterSeq}`);
      const attempt = attempts.shift() ?? { hang: true };
      return (async function* () {
        if (attempt.open) {
          onOpen();
        }
        for (const e of attempt.events ?? []) {
          yield e;
        }
        if (attempt.hang) {
          await new Promise((resolve) => signal.addEventListener('abort', resolve));
        }
        if (attempt.error) {
          throw attempt.error;
        }
      })();
    },
    sleep: async (ms) => {
      sleeps.push(ms);
    },
    onUnauthenticated: vi.fn(),
  };
  return { deps, log, sleeps };
}

async function until(check: () => boolean): Promise<void> {
  for (let i = 0; i < 200 && !check(); i++) {
    await new Promise((r) => setTimeout(r, 0));
  }
  expect(check()).toBe(true);
}

const progress = (seq: number, percent: number, message = `step ${seq}`) =>
  testEvent(seq, { kind: JobEventKind.PROGRESS, percent, message });
const finalState = (seq: number, state: JobState) =>
  testEvent(seq, { kind: JobEventKind.STATE, state, message: '', resultJson: '{"ok":true}' });

describe('watchBackoff', () => {
  it.each([
    [1, 1000],
    [2, 2000],
    [3, 4000],
    [4, 4000],
  ])('failure %i waits %i ms', (failures, ms) => {
    expect(watchBackoff(failures, CONFIG)).toBe(ms);
  });
});

describe('JobWatch', () => {
  it('streams events to the end and loads the final job', async () => {
    const { deps, log } = fakeDeps(
      [
        {
          open: true,
          events: [
            progress(1, 10),
            progress(2, 60, 'unpacking'),
            finalState(3, JobState.SUCCEEDED),
          ],
        },
      ],
      [testJob(), testJob({ state: JobState.SUCCEEDED, percent: 100 })],
    );
    const watch = new JobWatch(deps, CONFIG);
    watch.start('job-1');
    await until(() => watch.mode() === 'done');
    expect(watch.state()).toBe(JobState.SUCCEEDED);
    expect(watch.finished()).toBe(true);
    expect(watch.percent()).toBe(100);
    expect(watch.message()).toBe('unpacking');
    expect(watch.result()).toBe('{"ok":true}');
    expect(watch.lines().map((l) => l.id)).toEqual(['seq-1', 'seq-2', 'seq-3']);
    expect(log).toEqual(['get:job-1', 'watch:job-1:0', 'get:job-1']);
  });

  it('reconnects after the last sequence number and drops duplicates', async () => {
    const { deps, log, sleeps } = fakeDeps(
      [
        {
          open: true,
          events: [progress(1, 10), progress(2, 20)],
          error: new ConnectError('reset', Code.Unavailable),
        },
        { error: new ConnectError('down', Code.Unavailable) },
        { open: true, events: [progress(2, 20), progress(3, 30), finalState(4, JobState.FAILED)] },
      ],
      [testJob()],
    );
    const watch = new JobWatch(deps, CONFIG);
    watch.start('job-1');
    await until(() => watch.mode() === 'done');
    expect(log.filter((l) => l.startsWith('watch'))).toEqual([
      'watch:job-1:0',
      'watch:job-1:2',
      'watch:job-1:2',
    ]);
    expect(sleeps).toEqual([1000, 2000]);
    expect(watch.lines().map((l) => l.id)).toEqual(['seq-1', 'seq-2', 'seq-3', 'seq-4']);
    expect(watch.state()).toBe(JobState.FAILED);
    expect(watch.error()).toBeUndefined();
  });

  it('stops on a permanent error', async () => {
    const { deps } = fakeDeps(
      [{ error: new ConnectError('denied', Code.PermissionDenied) }],
      [testJob()],
    );
    const watch = new JobWatch(deps, CONFIG);
    watch.start('job-1');
    await until(() => watch.mode() === 'failed');
    expect(watch.error()?.kind).toBe('forbidden');
  });

  it('stops when the job does not exist', async () => {
    const { deps, log } = fakeDeps([], [new ConnectError('no job', Code.NotFound)]);
    const watch = new JobWatch(deps, CONFIG);
    watch.start('job-x');
    await until(() => watch.mode() === 'failed');
    expect(watch.error()?.kind).toBe('notFound');
    expect(log).toEqual(['get:job-x']);
  });

  it('reports an expired session', async () => {
    const { deps } = fakeDeps(
      [{ error: new ConnectError('expired', Code.Unauthenticated) }],
      [testJob()],
    );
    const watch = new JobWatch(deps, CONFIG);
    watch.start('job-1');
    await until(() => watch.mode() === 'failed');
    expect(deps.onUnauthenticated).toHaveBeenCalledTimes(1);
  });

  it('polls GetJob when streaming is not implemented', async () => {
    const { deps, sleeps } = fakeDeps(
      [{ error: new ConnectError('no streams', Code.Unimplemented) }],
      [
        testJob({ lastMessage: 'queued' }),
        testJob({ lastMessage: 'running apt' }),
        testJob({ state: JobState.SUCCEEDED, lastMessage: 'done' }),
      ],
    );
    const watch = new JobWatch(deps, CONFIG);
    watch.start('job-1');
    await until(() => watch.mode() === 'done');
    expect(watch.state()).toBe(JobState.SUCCEEDED);
    expect(watch.lines().map((l) => l.message)).toEqual(['running apt', 'done']);
    expect(sleeps).toEqual([5000]);
  });

  it('keeps at most maxLines lines', async () => {
    const events = Array.from({ length: 5 }, (_, i) => testEvent(i + 1));
    const { deps } = fakeDeps(
      [{ open: true, events: [...events, finalState(6, JobState.SUCCEEDED)] }],
      [testJob()],
    );
    const watch = new JobWatch(deps, { ...CONFIG, maxLines: 3 });
    watch.start('job-1');
    await until(() => watch.mode() === 'done');
    expect(watch.lines().map((l) => l.id)).toEqual(['seq-4', 'seq-5', 'seq-6']);
  });

  it('stops a hanging stream and restarts for another job', async () => {
    const { deps, log } = fakeDeps(
      [
        { open: true, hang: true },
        { open: true, hang: true },
      ],
      [testJob()],
    );
    const watch = new JobWatch(deps, CONFIG);
    watch.start('job-1');
    await until(() => watch.mode() === 'live');
    watch.start('job-2');
    await until(() => log.includes('watch:job-2:0'));
    watch.stop();
    expect(watch.mode()).toBe('idle');
  });

  it('takes over a canceled job and ignores other jobs', async () => {
    const { deps } = fakeDeps([{ open: true, hang: true }], [testJob()]);
    const watch = new JobWatch(deps, CONFIG);
    watch.start('job-1');
    await until(() => watch.mode() === 'live');
    watch.applyJob(testJob({ id: 'other', state: JobState.FAILED }));
    expect(watch.state()).toBe(JobState.RUNNING);
    watch.applyJob(testJob({ state: JobState.CANCELED, lastMessage: 'canceled by ada' }));
    expect(watch.state()).toBe(JobState.CANCELED);
    expect(watch.message()).toBe('canceled by ada');
    watch.stop();
  });
});
