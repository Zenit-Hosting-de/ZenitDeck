import { signal } from '@angular/core';
import { Code, ConnectError } from '@connectrpc/connect';
import {
  K8sWatchEventType,
  type K8sResourceEvent,
  type K8sResourceItem,
  type K8sTableColumn,
  type ListK8sResourcesResponse,
} from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import { toDate } from '../../core/format';
import type { ExplorerWatchSettings } from './k8s-explorer-settings';

/** One row of the live table. */
export interface TableRow {
  readonly uid: string;
  readonly name: string;
  readonly namespace: string;
  readonly createdAt: Date | undefined;
  /** Cells aligned with the columns, as the server table rendered them. */
  readonly cells: readonly string[];
  /** Object as JSON (masked by the panel for Secrets). */
  readonly object: string;
  /** True while the cells are older than the object (a re-list is pending). */
  readonly stale: boolean;
}

/**
 * State of the table:
 * - `loading`: first list running
 * - `live`: watch stream open (after SYNCED)
 * - `syncing`: watch stream open, initial snapshot not complete
 * - `reconnecting`: stream broke, next attempt after a delay
 * - `polling`: the type cannot be watched; the list is fetched periodically
 * - `failed`: the list itself was refused (see `error`)
 * - `stopped`
 */
export type TableMode =
  'loading' | 'syncing' | 'live' | 'reconnecting' | 'polling' | 'failed' | 'stopped';

/** What the table needs from the outside (tests pass fakes). */
export interface TableDeps {
  list(continueToken: string, signal: AbortSignal): Promise<ListK8sResourcesResponse>;
  /** Undefined: the type is not watched, the table polls. */
  watch?: (signal: AbortSignal) => AsyncIterable<K8sResourceEvent>;
  /** Read at every (re)start; false makes the table poll although `watch` is set. */
  canWatch?: () => boolean;
  sleep(ms: number, signal: AbortSignal): Promise<void>;
}

/** Codes after which the stream is not retried but replaced by polling. */
const POLL_INSTEAD = new Set([
  Code.PermissionDenied,
  Code.Unimplemented,
  Code.FailedPrecondition,
  Code.InvalidArgument,
]);

/** Codes of the list call that stop the table (retrying does not help). */
const FATAL_LIST = new Set([
  Code.PermissionDenied,
  Code.NotFound,
  Code.InvalidArgument,
  Code.Unauthenticated,
  Code.FailedPrecondition,
]);

/** Reads name, namespace, uid and creation time from object JSON; empty on parse errors. */
export function objectMeta(json: string): {
  name: string;
  namespace: string;
  uid: string;
  createdAt: Date | undefined;
} {
  try {
    const meta = (JSON.parse(json) as { metadata?: Record<string, unknown> }).metadata ?? {};
    const created = typeof meta['creationTimestamp'] === 'string' ? meta['creationTimestamp'] : '';
    const date = created ? new Date(created) : undefined;
    return {
      name: typeof meta['name'] === 'string' ? meta['name'] : '',
      namespace: typeof meta['namespace'] === 'string' ? meta['namespace'] : '',
      uid: typeof meta['uid'] === 'string' ? meta['uid'] : '',
      createdAt: date && !Number.isNaN(date.getTime()) ? date : undefined,
    };
  } catch {
    return { name: '', namespace: '', uid: '', createdAt: undefined };
  }
}

/** Converts a listed item into a row. */
export function rowFromItem(item: K8sResourceItem): TableRow {
  return {
    uid: item.uid || `${item.namespace}/${item.name}`,
    name: item.name,
    namespace: item.namespace,
    createdAt: toDate(item.createdAt),
    cells: item.cells,
    object: item.object,
    stale: false,
  };
}

/**
 * Cells for an object that arrived by watch: Name and Namespace columns are
 * known, the others keep their old value (or stay empty) until the next list.
 */
export function cellsForEvent(
  columns: readonly K8sTableColumn[],
  event: Pick<K8sResourceEvent, 'name' | 'namespace'>,
  previous: readonly string[] | undefined,
): string[] {
  return columns.map((col, i) => {
    const name = col.name.toLowerCase();
    if (col.format === 'name' || name === 'name') {
      return event.name;
    }
    if (name === 'namespace') {
      return event.namespace;
    }
    return previous?.[i] ?? '';
  });
}

/** Sorts rows by namespace, then name. */
export function sortRows(rows: Iterable<TableRow>): TableRow[] {
  return [...rows].sort(
    (a, b) => a.namespace.localeCompare(b.namespace) || a.name.localeCompare(b.name),
  );
}

/**
 * Live table of one resource type: ListResources for the server table
 * (columns and cells), then WatchResources for changes. Watch events are
 * applied at once (upsert by uid, removal on DELETED); because events carry
 * objects and not cells, the list is fetched again, debounced by
 * `relistDebounceMs`, to refresh the cells. A broken stream is reopened with
 * exponential backoff (list first, so nothing is missed). Types that cannot
 * be watched (Secrets, refused streams) are polled every `pollIntervalMs`.
 *
 * Paging: with a continue token the list is incomplete; then only known rows
 * are updated or removed by events, and `loadMore()` fetches the next page.
 */
export class ResourceTable {
  private readonly rowsByUid = signal<ReadonlyMap<string, TableRow>>(new Map());
  private readonly columnsSignal = signal<readonly K8sTableColumn[]>([]);
  private readonly modeSignal = signal<TableMode>('stopped');
  private readonly errorSignal = signal<unknown>(undefined);
  private readonly continueSignal = signal('');
  private readonly maskedSignal = signal(false);
  private readonly loadingMoreSignal = signal(false);

  readonly columns = this.columnsSignal.asReadonly();
  readonly mode = this.modeSignal.asReadonly();
  /** Error of the last failed list or stream (cleared on success). */
  readonly error = this.errorSignal.asReadonly();
  /** Token of the next page; empty when the list is complete. */
  readonly continueToken = this.continueSignal.asReadonly();
  readonly masked = this.maskedSignal.asReadonly();
  readonly loadingMore = this.loadingMoreSignal.asReadonly();

  private controller: AbortController | undefined;
  private relistTimer: ReturnType<typeof setTimeout> | undefined;
  private relisting = false;

  constructor(
    private readonly deps: TableDeps,
    private readonly settings: ExplorerWatchSettings,
  ) {}

  /** Rows sorted by namespace and name. */
  rows(): TableRow[] {
    return sortRows(this.rowsByUid().values());
  }

  /** Starts (or restarts) list and watch. */
  start(): void {
    this.stop();
    const controller = new AbortController();
    this.controller = controller;
    this.rowsByUid.set(new Map());
    this.columnsSignal.set([]);
    this.continueSignal.set('');
    this.errorSignal.set(undefined);
    this.modeSignal.set('loading');
    void this.run(controller.signal);
  }

  /** Stops list, watch and timers. */
  stop(): void {
    this.controller?.abort();
    this.controller = undefined;
    clearTimeout(this.relistTimer);
    this.relistTimer = undefined;
    if (this.modeSignal() !== 'failed') {
      this.modeSignal.set('stopped');
    }
  }

  /** Fetches the next page (when the list is incomplete). */
  async loadMore(): Promise<void> {
    const token = this.continueSignal();
    const signal = this.controller?.signal;
    if (!token || !signal || this.loadingMoreSignal()) {
      return;
    }
    this.loadingMoreSignal.set(true);
    try {
      const res = await this.deps.list(token, signal);
      if (signal.aborted) {
        return;
      }
      const next = new Map(this.rowsByUid());
      res.items.forEach((item) => next.set(rowFromItem(item).uid, rowFromItem(item)));
      this.rowsByUid.set(next);
      this.continueSignal.set(res.continueToken);
    } catch (err) {
      if (!signal.aborted) {
        this.errorSignal.set(err);
      }
    } finally {
      this.loadingMoreSignal.set(false);
    }
  }

  /** Applies one watch event; exported for tests through the class. */
  apply(event: K8sResourceEvent): void {
    const rows = this.rowsByUid();
    const meta = event.object ? objectMeta(event.object) : undefined;
    const uid = event.uid || meta?.uid || `${event.namespace}/${event.name}`;
    const complete = this.continueSignal() === '';
    switch (event.type) {
      case K8sWatchEventType.DELETED: {
        if (rows.has(uid)) {
          const next = new Map(rows);
          next.delete(uid);
          this.rowsByUid.set(next);
        }
        return;
      }
      case K8sWatchEventType.ADDED:
      case K8sWatchEventType.MODIFIED: {
        const known = rows.get(uid);
        if (!known && !complete) {
          return;
        }
        if (known && known.object === event.object) {
          return;
        }
        const next = new Map(rows);
        next.set(uid, {
          uid,
          name: event.name,
          namespace: event.namespace,
          createdAt: known?.createdAt ?? meta?.createdAt,
          cells: cellsForEvent(this.columnsSignal(), event, known?.cells),
          object: event.object,
          stale: true,
        });
        this.rowsByUid.set(next);
        this.scheduleRelist();
        return;
      }
      default:
        return;
    }
  }

  private async run(signal: AbortSignal): Promise<void> {
    let failures = 0;
    while (!signal.aborted) {
      try {
        await this.relist(signal);
      } catch (err) {
        if (signal.aborted) {
          return;
        }
        this.errorSignal.set(err);
        if (FATAL_LIST.has(ConnectError.from(err).code)) {
          this.modeSignal.set('failed');
          return;
        }
        failures++;
        this.modeSignal.set('reconnecting');
        await this.deps.sleep(this.backoff(failures), signal);
        continue;
      }
      if (!this.watchable()) {
        this.modeSignal.set('polling');
        await this.deps.sleep(this.settings.pollIntervalMs, signal);
        continue;
      }
      const result = await this.follow(signal);
      if (signal.aborted) {
        return;
      }
      if (result === 'poll') {
        await this.pollForever(signal);
        return;
      }
      failures = result === 'synced' ? 1 : failures + 1;
      this.modeSignal.set('reconnecting');
      await this.deps.sleep(this.backoff(failures), signal);
    }
  }

  /** Reads the stream until it ends; tells how it ended. */
  private async follow(signal: AbortSignal): Promise<'synced' | 'broken' | 'poll'> {
    const watch = this.deps.watch;
    if (!watch || !this.watchable()) {
      return 'poll';
    }
    this.modeSignal.set('syncing');
    let synced = false;
    const seen = new Set<string>();
    try {
      for await (const event of watch(signal)) {
        if (event.type === K8sWatchEventType.SYNCED) {
          synced = true;
          this.dropUnseen(seen);
          this.errorSignal.set(undefined);
          this.modeSignal.set('live');
          continue;
        }
        if (!synced && event.type !== K8sWatchEventType.DELETED) {
          seen.add(event.uid || objectMeta(event.object).uid);
        }
        this.apply(event);
      }
      return synced ? 'synced' : 'broken';
    } catch (err) {
      if (signal.aborted) {
        return 'broken';
      }
      this.errorSignal.set(err);
      const code = ConnectError.from(err).code;
      if (POLL_INSTEAD.has(code)) {
        return 'poll';
      }
      return synced || code === Code.ResourceExhausted ? 'synced' : 'broken';
    }
  }

  private async pollForever(signal: AbortSignal): Promise<void> {
    while (!signal.aborted) {
      this.modeSignal.set('polling');
      await this.deps.sleep(this.settings.pollIntervalMs, signal);
      if (signal.aborted) {
        return;
      }
      try {
        await this.relist(signal);
      } catch (err) {
        if (!signal.aborted) {
          this.errorSignal.set(err);
        }
      }
    }
  }

  /** Removes rows the snapshot did not contain (complete lists only). */
  private dropUnseen(seen: ReadonlySet<string>): void {
    if (this.continueSignal() !== '') {
      return;
    }
    const rows = this.rowsByUid();
    const keep = [...rows.entries()].filter(([uid]) => seen.has(uid));
    if (keep.length !== rows.size) {
      this.rowsByUid.set(new Map(keep));
    }
  }

  /** Fetches the first page and replaces the rows (keeps further pages' rows). */
  private async relist(signal: AbortSignal): Promise<void> {
    const res = await this.deps.list('', signal);
    if (signal.aborted) {
      return;
    }
    this.columnsSignal.set(res.columns);
    this.maskedSignal.set(res.masked);
    const next = new Map<string, TableRow>();
    res.items.forEach((item) => {
      const row = rowFromItem(item);
      next.set(row.uid, row);
    });
    if (res.continueToken !== '' && this.continueSignal() !== '') {
      // Keep the rows of pages fetched by loadMore().
      for (const [uid, row] of this.rowsByUid()) {
        if (!next.has(uid)) {
          next.set(uid, row);
        }
      }
    } else {
      this.continueSignal.set(res.continueToken);
    }
    this.rowsByUid.set(next);
    this.errorSignal.set(undefined);
  }

  private scheduleRelist(): void {
    if (this.relistTimer !== undefined || this.relisting) {
      return;
    }
    this.relistTimer = setTimeout(() => {
      this.relistTimer = undefined;
      const signal = this.controller?.signal;
      if (!signal || signal.aborted) {
        return;
      }
      this.relisting = true;
      this.relist(signal)
        .catch((err: unknown) => {
          if (!signal.aborted) {
            this.errorSignal.set(err);
          }
        })
        .finally(() => {
          this.relisting = false;
        });
    }, this.settings.relistDebounceMs);
  }

  private watchable(): boolean {
    return this.deps.watch !== undefined && this.deps.canWatch?.() !== false;
  }

  private backoff(failures: number): number {
    const exponent = Math.max(0, failures - 1);
    return Math.min(this.settings.backoffInitialMs * 2 ** exponent, this.settings.backoffMaxMs);
  }
}
