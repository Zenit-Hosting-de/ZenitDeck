import type { ZBadgeStatus, ZSort } from 'zenit-ui';
import { UnitOperation, type Unit } from '../../../gen/zenitdeck/agent/v1/services_pb';
import { formatBytes, formatDateTime, formatRelative, toDate } from '../../core/format';
import { TEXTE } from '../../i18n/texte';

/** State filter of the unit table. */
export type UnitStateFilter = 'all' | 'active' | 'failed' | 'inactive';

/** The operations of the row menu, in menu order. */
export type UnitOp = 'start' | 'stop' | 'restart' | 'reload' | 'enable' | 'disable';

/** Proto value of each {@link UnitOp}. */
export const UNIT_OPERATIONS: Readonly<Record<UnitOp, UnitOperation>> = {
  start: UnitOperation.START,
  stop: UnitOperation.STOP,
  restart: UnitOperation.RESTART,
  reload: UnitOperation.RELOAD,
  enable: UnitOperation.ENABLE,
  disable: UnitOperation.DISABLE,
};

/** Operations that change something hard to undo and are confirmed first. */
export const CONFIRMED_OPS: ReadonlySet<UnitOp> = new Set<UnitOp>(['stop', 'disable']);

/** One row of the unit table, already formatted. */
export interface UnitRow {
  readonly name: string;
  readonly description: string;
  readonly activeState: string;
  readonly subState: string;
  readonly state: { readonly badge: ZBadgeStatus; readonly text: string; readonly rank: number };
  readonly unitFileState: string;
  readonly enabledText: string;
  readonly memoryBytes: number | undefined;
  readonly memoryText: string;
  /** Restarts; `undefined` when the agent did not report details for this unit. */
  readonly restarts: number | undefined;
  readonly restartsText: string;
  readonly since: Date | undefined;
  readonly sinceText: string;
  readonly sinceTitle: string;
  /** Operations offered in the row menu. */
  readonly ops: readonly UnitOp[];
}

const RUNNING = new Set(['active', 'reloading', 'activating', 'refreshing']);
const TRANSITION = new Set(['reloading', 'activating', 'deactivating', 'refreshing', 'maintenance']);
const ENABLED = new Set(['enabled', 'enabled-runtime']);

/** Sort rank of an active state: problems first. */
const STATE_RANK: Readonly<Record<string, number>> = {
  failed: 0,
  activating: 1,
  deactivating: 1,
  reloading: 1,
  refreshing: 1,
  maintenance: 1,
  active: 2,
  inactive: 3,
};

/** Badge and text of an active/sub state pair. */
export function unitStateView(
  activeState: string,
  subState: string,
): { badge: ZBadgeStatus; text: string; rank: number } {
  const label = TEXTE.dienste.zustaende[activeState] ?? (activeState || TEXTE.dienste.unbekannt);
  const text = subState && subState !== activeState ? `${label} (${subState})` : label;
  let badge: ZBadgeStatus = 'neutral';
  if (activeState === 'active') {
    badge = 'success';
  } else if (activeState === 'failed') {
    badge = 'danger';
  } else if (TRANSITION.has(activeState)) {
    badge = 'warning';
  }
  return { badge, text, rank: STATE_RANK[activeState] ?? 4 };
}

/** Operations that make sense for a unit in its current state. */
export function availableOps(unit: Pick<Unit, 'activeState' | 'unitFileState'>): UnitOp[] {
  const ops: UnitOp[] = [];
  const running = RUNNING.has(unit.activeState);
  if (!running) {
    ops.push('start');
  }
  if (running || unit.activeState === 'failed') {
    ops.push('restart');
  }
  if (unit.activeState === 'active') {
    ops.push('reload');
  }
  if (unit.unitFileState === 'disabled') {
    ops.push('enable');
  }
  if (running) {
    ops.push('stop');
  }
  if (ENABLED.has(unit.unitFileState)) {
    ops.push('disable');
  }
  return ops;
}

/** True if the agent filled the UnitStatus-only fields (memory, CPU, restarts). */
function hasDetails(unit: Unit): boolean {
  return unit.memoryBytes !== undefined || unit.cpuNsec !== undefined || unit.restarts > 0;
}

/** Turns units into table rows. */
export function toUnitRows(units: readonly Unit[], now: Date, locale: string): UnitRow[] {
  return units.map((unit) => {
    const since = toDate(unit.since);
    const memoryBytes = unit.memoryBytes === undefined ? undefined : Number(unit.memoryBytes);
    const restarts = hasDetails(unit) ? unit.restarts : undefined;
    return {
      name: unit.name,
      description: unit.description,
      activeState: unit.activeState,
      subState: unit.subState,
      state: unitStateView(unit.activeState, unit.subState),
      unitFileState: unit.unitFileState,
      enabledText: unit.unitFileState
        ? (TEXTE.dienste.autostartZustaende[unit.unitFileState] ?? unit.unitFileState)
        : TEXTE.dienste.unbekannt,
      memoryBytes,
      memoryText: memoryBytes === undefined ? TEXTE.dienste.unbekannt : formatBytes(memoryBytes, locale),
      restarts,
      restartsText: restarts === undefined ? TEXTE.dienste.unbekannt : String(restarts),
      since,
      sinceText: since ? formatRelative(since, now, locale) : TEXTE.dienste.unbekannt,
      sinceTitle: since ? formatDateTime(since, locale) : '',
      ops: availableOps(unit),
    };
  });
}

/** True if a row passes the state filter. */
export function matchesState(row: Pick<UnitRow, 'activeState'>, filter: UnitStateFilter): boolean {
  switch (filter) {
    case 'all':
      return true;
    case 'active':
      return RUNNING.has(row.activeState);
    case 'failed':
      return row.activeState === 'failed';
    case 'inactive':
      return row.activeState === 'inactive' || row.activeState === 'deactivating';
  }
}

/** Filters rows by state and by a case-insensitive search in name and description. */
export function filterUnitRows(
  rows: readonly UnitRow[],
  filter: UnitStateFilter,
  search: string,
): UnitRow[] {
  const needle = search.trim().toLocaleLowerCase();
  return rows.filter(
    (row) =>
      matchesState(row, filter) &&
      (!needle ||
        row.name.toLocaleLowerCase().includes(needle) ||
        row.description.toLocaleLowerCase().includes(needle)),
  );
}

type SortValue = string | number | undefined;

const SORT_KEYS: Readonly<Record<string, (row: UnitRow) => SortValue>> = {
  name: (r) => r.name,
  description: (r) => r.description,
  state: (r) => r.state.rank,
  enabled: (r) => r.enabledText,
  memory: (r) => r.memoryBytes,
  restarts: (r) => r.restarts,
  since: (r) => r.since?.getTime(),
};

/**
 * Sorts rows by the table's sort state. Missing values go last in both
 * directions; ties are broken by name.
 */
export function sortUnitRows(rows: readonly UnitRow[], sort: ZSort | null): UnitRow[] {
  const key = sort ? SORT_KEYS[sort.key] : undefined;
  if (!sort || !key) {
    return [...rows];
  }
  const dir = sort.direction === 'asc' ? 1 : -1;
  return [...rows].sort((a, b) => {
    const va = key(a);
    const vb = key(b);
    if (va === undefined || vb === undefined) {
      if (va !== vb) {
        return va === undefined ? 1 : -1;
      }
    } else if (va !== vb) {
      const cmp =
        typeof va === 'number' && typeof vb === 'number'
          ? va - vb
          : String(va).localeCompare(String(vb), 'de');
      return cmp * dir;
    }
    return a.name.localeCompare(b.name, 'de');
  });
}

/** Replaces the unit with the same name in `units` (or appends it). */
export function replaceUnit(units: readonly Unit[], unit: Unit): Unit[] {
  const index = units.findIndex((u) => u.name === unit.name);
  if (index < 0) {
    return [...units, unit];
  }
  const next = [...units];
  next[index] = unit;
  return next;
}
