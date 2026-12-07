import { create } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import {
  K8sResourceEventSchema,
  K8sWatchEventType,
  ListK8sResourcesResponseSchema,
  type K8sResourceEvent,
  type ListK8sResourcesResponse,
} from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import { ResourceTable, cellsForEvent, objectMeta, type TableDeps } from './resource-table';
import { podJson } from './testing';

const SETTINGS = { backoffInitialMs: 1, backoffMaxMs: 4, relistDebounceMs: 5, pollIntervalMs: 1 };

function listResponse(names: string[], continueToken = ''): ListK8sResourcesResponse {
  return create(ListK8sResourcesResponseSchema, {
    columns: [
      { name: 'Name', type: 'string', format: 'name' },
      { name: 'Ready', type: 'string' },
      { name: 'Age', type: 'string' },
      { name: 'IP', type: 'string', priority: 1 },
    ],
    items: names.map((n) => ({
      name: n,
      namespace: 'default',
      uid: `uid-${n}`,
      object: podJson(n),
      cells: [n, '1/1', '5m', '10.0.0.1'],
    })),
    continueToken,
    remainingItemCount: -1n,
  });
}

function ev(type: K8sWatchEventType, name = '', object = ''): K8sResourceEvent {
  return create(K8sResourceEventSchema, {
    type,
    name,
    namespace: name ? 'default' : '',
    uid: name ? `uid-${name}` : '',
    object,
  });
}

/** A controllable stream: push events, end or fail it. */
class FakeStream {
  private queue: (K8sResourceEvent | Error | null)[] = [];
  private wake: (() => void) | undefined;
  push(item: K8sResourceEvent | Error | null): void {
    this.queue.push(item);
    this.wake?.();
  }
  async *iterate(signal: AbortSignal): AsyncIterable<K8sResourceEvent> {
    while (!signal.aborted) {
      const item = this.queue.shift();
      if (item === undefined) {
        await new Promise<void>((r) => {
          this.wake = r;
          signal.addEventListener('abort', () => r(), { once: true });
        });
        continue;
      }
      if (item === null) {
        return;
      }
      if (item instanceof Error) {
        throw item;
      }
      yield item;
    }
  }
}

const tick = (ms = 0) => new Promise((r) => setTimeout(r, ms));

function setup(opts: { lists?: (() => ListK8sResourcesResponse | Error)[]; watch?: boolean } = {}) {
  const lists = opts.lists ?? [() => listResponse(['a', 'b'])];
  let call = 0;
  const listCalls: string[] = [];
  const streams: FakeStream[] = [];
  const deps: TableDeps = {
    list: async (token) => {
      listCalls.push(token);
      const r = lists[Math.min(call++, lists.length - 1)]();
      if (r instanceof Error) {
        throw r;
      }
      return r;
    },
    watch: (signal) => {
      const s = new FakeStream();
      streams.push(s);
      return s.iterate(signal);
    },
    canWatch: () => opts.watch !== false,
    sleep: (ms, signal) =>
      new Promise((r) => {
        const t = setTimeout(r, ms);
        signal.addEventListener('abort', () => {
          clearTimeout(t);
          r();
        });
      }),
  };
  const table = new ResourceTable(deps, SETTINGS);
  return { table, listCalls, streams };
}

describe('ResourceTable', () => {
  it('lists, syncs the snapshot and applies watch events', async () => {
    const { table, listCalls, streams } = setup({
      lists: [() => listResponse(['a', 'b', 'gone']), () => listResponse(['a', 'b', 'c'])],
    });
    table.start();
    await tick();
    expect(table.mode()).toBe('syncing');
    expect(table.rows().map((r) => r.name)).toEqual(['a', 'b', 'gone']);
    expect(table.columns()).toHaveLength(4);

    const s = streams[0];
    s.push(ev(K8sWatchEventType.ADDED, 'a', podJson('a')));
    s.push(ev(K8sWatchEventType.ADDED, 'b', podJson('b')));
    s.push(ev(K8sWatchEventType.SYNCED));
    await tick();
    expect(table.mode()).toBe('live');
    // "gone" was not in the snapshot.
    expect(table.rows().map((r) => r.name)).toEqual(['a', 'b']);

    s.push(ev(K8sWatchEventType.ADDED, 'c', podJson('c')));
    s.push(ev(K8sWatchEventType.DELETED, 'a'));
    await tick();
    const c = table.rows().find((r) => r.name === 'c');
    expect(c?.stale).toBe(true);
    expect(c?.cells).toEqual(['c', '', '', '']);
    expect(table.rows().map((r) => r.name)).toEqual(['b', 'c']);

    // The debounced re-list refreshes the cells.
    await tick(20);
    expect(listCalls).toHaveLength(2);
    expect(table.rows().find((r) => r.name === 'c')?.stale).toBe(false);
    table.stop();
    expect(table.mode()).toBe('stopped');
  });

  it('ignores an unchanged object', async () => {
    const { table, listCalls, streams } = setup();
    table.start();
    await tick();
    streams[0].push(ev(K8sWatchEventType.MODIFIED, 'a', podJson('a')));
    await tick(20);
    expect(table.rows().find((r) => r.name === 'a')?.stale).toBe(false);
    expect(listCalls).toHaveLength(1);
    table.stop();
  });

  it('polls types that cannot be watched', async () => {
    const { table, listCalls, streams } = setup({ watch: false });
    table.start();
    await tick(15);
    expect(table.mode()).toBe('polling');
    expect(streams).toHaveLength(0);
    expect(listCalls.length).toBeGreaterThan(1);
    table.stop();
  });

  it('stops on a refused list', async () => {
    const { table, listCalls } = setup({
      lists: [() => new ConnectError('forbidden', Code.PermissionDenied)],
    });
    table.start();
    await tick(10);
    expect(table.mode()).toBe('failed');
    expect(listCalls).toHaveLength(1);
    expect(ConnectError.from(table.error()).code).toBe(Code.PermissionDenied);
    table.stop();
    expect(table.mode()).toBe('failed');
  });

  it('retries a failing list with backoff', async () => {
    const { table, listCalls } = setup({
      lists: [() => new ConnectError('down', Code.Unavailable), () => listResponse(['a'])],
    });
    table.start();
    await tick(10);
    expect(listCalls.length).toBeGreaterThanOrEqual(2);
    expect(table.rows().map((r) => r.name)).toEqual(['a']);
    table.stop();
  });

  it('falls back to polling when the stream is refused', async () => {
    const { table, streams } = setup();
    table.start();
    await tick();
    streams[0].push(new ConnectError('secrets are not watched', Code.PermissionDenied));
    await tick(5);
    expect(table.mode()).toBe('polling');
    table.stop();
  });

  it('reconnects after a broken stream, listing first', async () => {
    const { table, listCalls, streams } = setup();
    table.start();
    await tick();
    streams[0].push(new ConnectError('slow client', Code.ResourceExhausted));
    await tick(10);
    expect(streams.length).toBeGreaterThanOrEqual(2);
    expect(listCalls.length).toBeGreaterThanOrEqual(2);
    table.stop();
  });

  it('pages: ignores unknown objects and loads more', async () => {
    const { table, listCalls, streams } = setup({
      lists: [() => listResponse(['a'], 'next'), () => listResponse(['b'])],
    });
    table.start();
    await tick();
    expect(table.continueToken()).toBe('next');
    streams[0].push(ev(K8sWatchEventType.ADDED, 'z', podJson('z')));
    await tick();
    expect(table.rows().map((r) => r.name)).toEqual(['a']);
    await table.loadMore();
    expect(listCalls).toEqual(['', 'next']);
    expect(table.rows().map((r) => r.name)).toEqual(['a', 'b']);
    expect(table.continueToken()).toBe('');
    table.stop();
  });
});

describe('helpers', () => {
  it('reads object metadata', () => {
    expect(objectMeta(podJson('x', 'ns'))).toEqual({
      name: 'x',
      namespace: 'ns',
      uid: 'uid-x',
      createdAt: new Date('2026-12-07T10:00:00Z'),
    });
    expect(objectMeta('{').name).toBe('');
  });

  it('fills name and namespace cells of watched objects', () => {
    const cols = [
      { name: 'Name', format: 'name' },
      { name: 'Namespace', format: '' },
      { name: 'Status', format: '' },
    ].map((c) => ({ ...c, type: 'string', description: '', priority: 0 })) as never;
    expect(cellsForEvent(cols, { name: 'n', namespace: 'ns' }, ['old', 'x', 'Running'])).toEqual([
      'n',
      'ns',
      'Running',
    ]);
  });
});
