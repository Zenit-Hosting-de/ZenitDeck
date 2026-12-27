import { create } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import type { JournalEntry } from '../../../gen/zenitdeck/agent/v1/services_pb';
import {
  FollowJournalResponseSchema,
  type FollowJournalResponse,
} from '../../../gen/zenitdeck/api/v1/services_pb';
import {
  JournalSession,
  followBackoff,
  toLogEntry,
  type JournalDeps,
  type JournalRequest,
  type JournalSessionConfig,
} from './journal-session';
import type { JournalPage, JournalQueryParams } from './services-api';
import { testEntry } from './testing';

const CONFIG: JournalSessionConfig = {
  queryLimit: 3,
  maxLines: 5,
  followBacklog: 10,
  followBackoffInitialMs: 1000,
  followBackoffMaxMs: 4000,
};

const REQUEST: JournalRequest = {
  filter: { serverId: 'srv-1', unit: 'nginx.service', grep: '', maxPriority: undefined },
  rangeSeconds: 3600,
  bootCurrent: false,
};

const NOW = Date.parse('2026-12-07T13:00:00Z');

const msg = (entries: JournalEntry[], dropped = 0n): FollowJournalResponse =>
  create(FollowJournalResponseSchema, { entries, dropped });
const range = (from: number, to: number) =>
  Array.from({ length: to - from + 1 }, (_, i) => testEntry(from + i));
const unavailable = () => new ConnectError('offline', Code.Unavailable);

/** One scripted follow attempt. */
interface Attempt {
  readonly open?: boolean;
  readonly messages?: readonly FollowJournalResponse[];
  readonly error?: ConnectError;
  readonly hang?: boolean;
}

/** Fake dependencies; `log` records every call in order. */
function fakeDeps(pages: (JournalPage | Error)[], attempts: Attempt[]) {
  const log: string[] = [];
  const queries: JournalQueryParams[] = [];
  const deps: JournalDeps = {
    query: async (params) => {
      queries.push(params);
      log.push(`query${params.until ? ':older' : ''}`);
      const page = pages.shift() ?? { entries: [], nextCursor: '', truncated: false };
      if (page instanceof Error) {
        throw page;
      }
      return page;
    },
    follow: (filter, backlog, { signal, onOpen }) => {
      const attempt = attempts.shift() ?? { hang: true, open: true };
      log.push(`follow:${filter.unit}:${backlog}`);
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
    sleep: async (ms) => {
      log.push(`sleep:${ms}`);
    },
    now: () => NOW,
    onUnauthenticated: () => log.push('unauthenticated'),
  };
  return { deps, log, queries };
}

const messages = (s: JournalSession) => s.entries().map((e) => e.message);

describe('followBackoff', () => {
  it.each([
    { failures: 1, want: 1000 },
    { failures: 2, want: 2000 },
    { failures: 3, want: 4000 },
    { failures: 9, want: 4000 },
  ])('waits $want ms after $failures failures', ({ failures, want }) => {
    expect(followBackoff(failures, CONFIG)).toBe(want);
  });
});

describe('toLogEntry', () => {
  it.each([
    { name: 'unit as source', entry: testEntry(1), unit: 'nginx.service', id: 'c1' },
    { name: 'identifier without unit', entry: testEntry(2, { unit: '' }), unit: 'nginx', id: 'c2' },
  ])('$name', ({ entry, unit, id }) => {
    const line = toLogEntry(entry);
    expect(line.unit).toBe(unit);
    expect(line.id).toBe(id);
    expect(line.time?.toISOString()).toBe(new Date(Date.parse('2026-12-07T12:00:00Z') + Number(id.slice(1)) * 1000).toISOString());
  });

  it('invents a key without cursor and leaves missing time undefined', () => {
    expect(toLogEntry(testEntry(1, { cursor: '' })).id).toMatch(/^local-/);
    expect(toLogEntry(testEntry(1, { time: undefined })).time).toBeUndefined();
  });
});

describe('JournalSession', () => {
  it('loads the newest entries of the window without following', async () => {
    const { deps, log, queries } = fakeDeps([{ entries: range(1, 3), nextCursor: 'c3', truncated: true }], []);
    const session = new JournalSession(deps, CONFIG);
    await session.load({ ...REQUEST, bootCurrent: true }, false);
    expect(messages(session)).toEqual(['line 1', 'line 2', 'line 3']);
    expect(session.hasOlder()).toBe(true);
    expect(session.mode()).toBe('off');
    expect(log).toEqual(['query']);
    expect(queries[0]).toMatchObject({
      serverId: 'srv-1',
      unit: 'nginx.service',
      limit: 3,
      bootCurrent: true,
      since: new Date(NOW - 3600_000),
    });
  });

  it('queries the whole journal for range 0', async () => {
    const { deps, queries } = fakeDeps([], []);
    await new JournalSession(deps, CONFIG).load({ ...REQUEST, rangeSeconds: 0 }, false);
    expect(queries[0].since).toBeUndefined();
  });

  it('follows after the query, drops duplicates of the backlog and counts dropped entries', async () => {
    const { deps, log } = fakeDeps(
      [{ entries: range(1, 2), nextCursor: 'c2', truncated: false }],
      [{ open: true, messages: [msg(range(1, 3)), msg([testEntry(4)], 7n)], hang: true }],
    );
    const session = new JournalSession(deps, CONFIG);
    await session.load(REQUEST, true);
    await vi.waitFor(() => expect(messages(session)).toEqual(['line 1', 'line 2', 'line 3', 'line 4']));
    expect(session.mode()).toBe('live');
    expect(session.dropped()).toBe(7);
    expect(log).toEqual(['query', 'follow:nginx.service:10']);
    session.stop();
    expect(session.mode()).toBe('off');
  });

  it.each<{ name: string; attempts: Attempt[]; wantLog: string[] }>([
    {
      name: 'reconnects with growing backoff',
      attempts: [{ error: unavailable() }, { error: unavailable() }, { open: true, hang: true }],
      wantLog: ['query', 'follow:nginx.service:10', 'sleep:1000', 'follow:nginx.service:10', 'sleep:2000', 'follow:nginx.service:10'],
    },
    {
      name: 'resets the backoff after a healthy stream ended',
      attempts: [{ error: unavailable() }, { open: true }, { open: true, hang: true }],
      wantLog: ['query', 'follow:nginx.service:10', 'sleep:1000', 'follow:nginx.service:10', 'sleep:1000', 'follow:nginx.service:10'],
    },
  ])('$name', async ({ attempts, wantLog }) => {
    const { deps, log } = fakeDeps([], attempts);
    const session = new JournalSession(deps, CONFIG);
    await session.load(REQUEST, true);
    await vi.waitFor(() => expect(log).toEqual(wantLog));
    await vi.waitFor(() => expect(session.mode()).toBe('live'));
    session.stop();
  });

  it.each([
    { code: Code.FailedPrecondition, kind: 'rejected' },
    { code: Code.PermissionDenied, kind: 'forbidden' },
    { code: Code.Unimplemented, kind: 'unsupported' },
  ])('stops following on $kind', async ({ code, kind }) => {
    const { deps, log } = fakeDeps([], [{ error: new ConnectError('no', code) }]);
    const session = new JournalSession(deps, CONFIG);
    await session.load(REQUEST, true);
    await vi.waitFor(() => expect(session.mode()).toBe('failed'));
    expect(session.followError()?.kind).toBe(kind);
    expect(log).toEqual(['query', 'follow:nginx.service:10']);
  });

  it('expires the session on Unauthenticated', async () => {
    const { deps, log } = fakeDeps([new ConnectError('no', Code.Unauthenticated)], []);
    const session = new JournalSession(deps, CONFIG);
    await session.load(REQUEST, true);
    expect(log).toEqual(['query', 'unauthenticated']);
    expect(session.mode()).toBe('off');
  });

  it('keeps following after a failed query while the server is offline', async () => {
    const { deps, log } = fakeDeps([unavailable()], [{ open: true, hang: true }]);
    const session = new JournalSession(deps, CONFIG);
    await session.load(REQUEST, true);
    expect(session.error()?.kind).toBe('offline');
    await vi.waitFor(() => expect(session.mode()).toBe('live'));
    expect(log).toEqual(['query', 'follow:nginx.service:10']);
    session.stop();
  });

  it('does not follow after a permanent query error', async () => {
    const { deps, log } = fakeDeps([new ConnectError('bad', Code.InvalidArgument)], []);
    const session = new JournalSession(deps, CONFIG);
    await session.load(REQUEST, true);
    expect(session.error()?.kind).toBe('invalid');
    expect(log).toEqual(['query']);
  });

  it('holds entries back while paused and appends them on resume', async () => {
    let push: ((m: FollowJournalResponse) => void) | undefined;
    const { deps } = fakeDeps([{ entries: range(1, 1), nextCursor: 'c1', truncated: false }], []);
    deps.follow = (_filter, _backlog, { signal, onOpen }) =>
      (async function* () {
        onOpen();
        while (!signal.aborted) {
          const next = await new Promise<FollowJournalResponse | undefined>((resolve) => {
            push = resolve;
            signal.addEventListener('abort', () => resolve(undefined));
          });
          if (next) {
            yield next;
          }
        }
      })();
    const session = new JournalSession(deps, CONFIG);
    await session.load(REQUEST, true);
    await vi.waitFor(() => expect(push).toBeDefined());
    session.pause();
    push?.(msg([testEntry(2), testEntry(3)]));
    await vi.waitFor(() => expect(session.pending()).toBe(2));
    expect(messages(session)).toEqual(['line 1']);
    session.resume();
    expect(messages(session)).toEqual(['line 1', 'line 2', 'line 3']);
    expect(session.pending()).toBe(0);
    session.stop();
  });

  it('caps the kept entries and drops the oldest', async () => {
    const { deps } = fakeDeps(
      [{ entries: range(1, 3), nextCursor: 'c3', truncated: false }],
      [{ open: true, messages: [msg(range(4, 7))], hang: true }],
    );
    const session = new JournalSession(deps, CONFIG);
    await session.load(REQUEST, true);
    await vi.waitFor(() => expect(messages(session)).toEqual(['line 3', 'line 4', 'line 5', 'line 6', 'line 7']));
    expect(session.capped()).toBe(true);
    expect(session.hasOlder()).toBe(true);
    session.stop();
  });

  it('loads older entries before the oldest one and drops duplicates', async () => {
    const { deps, queries } = fakeDeps(
      [
        { entries: range(5, 6), nextCursor: 'c6', truncated: true },
        { entries: range(3, 5), nextCursor: 'c5', truncated: false },
      ],
      [],
    );
    const session = new JournalSession(deps, CONFIG);
    await session.load(REQUEST, false);
    await session.loadOlder();
    expect(messages(session)).toEqual(['line 3', 'line 4', 'line 5', 'line 6']);
    expect(session.hasOlder()).toBe(false);
    expect(queries[1].until?.toISOString()).toBe('2026-12-07T12:00:05.000Z');
    expect(session.newerTrimmed()).toBe(false);
  });

  it('stops following when older entries push the newest out', async () => {
    const { deps } = fakeDeps(
      [
        { entries: range(10, 12), nextCursor: 'c12', truncated: true },
        { entries: range(7, 9), nextCursor: 'c9', truncated: true },
      ],
      [{ open: true, hang: true }],
    );
    const session = new JournalSession(deps, CONFIG);
    await session.load(REQUEST, true);
    await vi.waitFor(() => expect(session.mode()).toBe('live'));
    await session.loadOlder();
    expect(messages(session)).toEqual(['line 7', 'line 8', 'line 9', 'line 10', 'line 11']);
    expect(session.newerTrimmed()).toBe(true);
    expect(session.mode()).toBe('off');
  });

  it('switches the follow on and off', async () => {
    const { deps, log } = fakeDeps([], [{ open: true, hang: true }]);
    const session = new JournalSession(deps, CONFIG);
    await session.load(REQUEST, false);
    session.setFollow(true);
    await vi.waitFor(() => expect(session.mode()).toBe('live'));
    session.setFollow(false);
    expect(session.mode()).toBe('off');
    expect(log).toEqual(['query', 'follow:nginx.service:10']);
  });

  it('aborts an in-flight load and skips follow if setFollow(false) runs while querying', async () => {
    let resolveFirst!: (page: JournalPage) => void;
    let firstSignal!: AbortSignal;
    let queryCount = 0;
    const { deps, log } = fakeDeps([], [{ open: true, hang: true }]);
    deps.query = (_params, signal) => {
      queryCount++;
      if (queryCount === 1) {
        firstSignal = signal;
        return new Promise<JournalPage>((resolve) => {
          resolveFirst = resolve;
        });
      }
      log.push('query:2');
      return Promise.resolve({ entries: [testEntry(9)], nextCursor: 'c9', truncated: false });
    };
    const session = new JournalSession(deps, CONFIG);
    const first = session.load(REQUEST, true);
    session.setFollow(false);
    const second = session.load(REQUEST, false);
    expect(firstSignal.aborted).toBe(true);
    resolveFirst({ entries: [testEntry(1)], nextCursor: 'c1', truncated: false });
    await Promise.all([first, second]);
    expect(messages(session)).toEqual(['line 9']);
    expect(session.mode()).toBe('off');
    expect(log).toEqual(['query:2']);
  });

  it('caps pending entries while paused and flushes them on setFollow(false)', async () => {
    let push: ((m: FollowJournalResponse) => void) | undefined;
    const { deps } = fakeDeps([{ entries: [testEntry(1)], nextCursor: 'c1', truncated: false }], []);
    deps.follow = (_filter, _backlog, { signal, onOpen }) =>
      (async function* () {
        onOpen();
        while (!signal.aborted) {
          const next = await new Promise<FollowJournalResponse | undefined>((resolve) => {
            push = resolve;
            signal.addEventListener('abort', () => resolve(undefined), { once: true });
          });
          if (next) {
            yield next;
          }
        }
      })();
    const session = new JournalSession(deps, CONFIG);
    await session.load(REQUEST, true);
    await vi.waitFor(() => expect(push).toBeDefined());

    session.pause();
    push?.(msg(range(2, 8)));
    await vi.waitFor(() => expect(session.pending()).toBe(5));
    expect(session.capped()).toBe(true);
    expect(messages(session)).toEqual(['line 1']);

    // Turning follow off stops the stream and flushes pending entries.
    session.setFollow(false);
    expect(session.mode()).toBe('off');
    expect(session.paused()).toBe(false);
    expect(session.pending()).toBe(0);
    expect(messages(session)).toEqual(['line 4', 'line 5', 'line 6', 'line 7', 'line 8']);
  });

  it('guards loadOlder when empty/timeless and handles older errors and Unauthenticated', async () => {
    const empty = fakeDeps([], []);
    const sEmpty = new JournalSession(empty.deps, CONFIG);
    await sEmpty.loadOlder();
    expect(empty.log).toEqual([]);

    const timeless = fakeDeps([{ entries: [testEntry(1, { time: undefined })], nextCursor: 'c1', truncated: true }], []);
    const sTimeless = new JournalSession(timeless.deps, CONFIG);
    await sTimeless.load(REQUEST, false);
    await sTimeless.loadOlder();
    expect(timeless.log).toEqual(['query']);

    const fail = fakeDeps(
      [{ entries: [testEntry(2)], nextCursor: 'c2', truncated: true }, new ConnectError('down', Code.Unavailable)],
      [],
    );
    const sFail = new JournalSession(fail.deps, CONFIG);
    await sFail.load(REQUEST, false);
    await sFail.loadOlder();
    expect(sFail.error()?.kind).toBe('offline');
    expect(messages(sFail)).toEqual(['line 2']);

    const unauth = fakeDeps(
      [{ entries: [testEntry(2)], nextCursor: 'c2', truncated: true }, new ConnectError('expired', Code.Unauthenticated)],
      [],
    );
    const sUnauth = new JournalSession(unauth.deps, CONFIG);
    await sUnauth.load(REQUEST, false);
    await sUnauth.loadOlder();
    expect(unauth.log).toContain('unauthenticated');
    expect(sUnauth.mode()).toBe('off');
  });

  it('reloads when setFollow(true) is called after newerTrimmed, and handles Unauthenticated on follow', async () => {
    const { deps, log } = fakeDeps(
      [
        { entries: range(10, 12), nextCursor: 'c12', truncated: true },
        { entries: range(7, 9), nextCursor: 'c9', truncated: true },
        { entries: range(20, 21), nextCursor: 'c21', truncated: false },
      ],
      [{ open: true, hang: true }, { error: new ConnectError('expired', Code.Unauthenticated) }],
    );
    const session = new JournalSession(deps, CONFIG);
    await session.load(REQUEST, true);
    await vi.waitFor(() => expect(session.mode()).toBe('live'));
    await session.loadOlder();
    expect(session.newerTrimmed()).toBe(true);

    session.setFollow(true);
    await vi.waitFor(() => expect(log).toContain('unauthenticated'));
    expect(session.mode()).toBe('off');
    expect(messages(session)).toEqual(['line 20', 'line 21']);
  });
});
