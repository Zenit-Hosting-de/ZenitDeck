import type { ZSort } from 'zenit-ui';
import type { ServerUpdates } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { formatDateTime, formatRelative, toDate } from '../../core/format';
import { TEXTE } from '../../i18n/texte';

/** One row of the fleet overview. */
export interface FleetRow {
  readonly id: string;
  readonly name: string;
  readonly connected: boolean;
  readonly security: number;
  readonly total: number;
  /** False when the package manager cannot classify security updates. */
  readonly securityInfoAvailable: boolean;
  readonly rebootRequired: boolean;
  readonly refreshedAt: Date | undefined;
  /** "vor 5 Minuten" or "Nie abgefragt". */
  readonly refreshedText: string;
  /** Absolute time for the tooltip/title; empty if never refreshed. */
  readonly refreshedTitle: string;
  readonly refreshError: string;
}

/** View filter of the fleet overview. */
export type FleetFilter = 'all' | 'security' | 'reboot';

/** Turns the ListUpdates answer into rows. */
export function toFleetRows(
  servers: readonly ServerUpdates[],
  now: Date,
  locale: string,
): FleetRow[] {
  return servers.map((s) => {
    const refreshedAt = toDate(s.refreshedAt);
    return {
      id: s.serverId,
      name: s.serverName || s.serverId,
      connected: s.connected,
      security: s.securityCount,
      total: s.totalCount,
      securityInfoAvailable: s.securityInfoAvailable,
      rebootRequired: s.rebootRequired,
      refreshedAt,
      refreshedText: refreshedAt
        ? formatRelative(refreshedAt, now, locale)
        : TEXTE.updates.flotte.nie,
      refreshedTitle: refreshedAt ? formatDateTime(refreshedAt, locale) : '',
      refreshError: s.refreshError,
    };
  });
}

/** Filters rows by the view. */
export function filterFleetRows(rows: readonly FleetRow[], filter: FleetFilter): FleetRow[] {
  switch (filter) {
    case 'security':
      return rows.filter((r) => r.security > 0);
    case 'reboot':
      return rows.filter((r) => r.rebootRequired);
    default:
      return [...rows];
  }
}

const collator = new Intl.Collator('de', { numeric: true, sensitivity: 'base' });

/**
 * Sorts rows by the table sort. Without one, servers with security updates
 * come first (most first), then pending reboots, then by name.
 */
export function sortFleetRows(rows: readonly FleetRow[], sort: ZSort | null): FleetRow[] {
  const byName = (a: FleetRow, b: FleetRow) => collator.compare(a.name, b.name);
  if (!sort) {
    return [...rows].sort(
      (a, b) =>
        b.security - a.security ||
        Number(b.rebootRequired) - Number(a.rebootRequired) ||
        b.total - a.total ||
        byName(a, b),
    );
  }
  const dir = sort.direction === 'desc' ? -1 : 1;
  const time = (r: FleetRow) => r.refreshedAt?.getTime() ?? 0;
  const primary: (a: FleetRow, b: FleetRow) => number =
    sort.key === 'security'
      ? (a, b) => a.security - b.security
      : sort.key === 'total'
        ? (a, b) => a.total - b.total
        : sort.key === 'reboot'
          ? (a, b) => Number(a.rebootRequired) - Number(b.rebootRequired)
          : sort.key === 'refreshed'
            ? (a, b) => time(a) - time(b)
            : sort.key === 'connected'
              ? (a, b) => Number(a.connected) - Number(b.connected)
              : byName;
  return [...rows].sort((a, b) => dir * primary(a, b) || byName(a, b));
}

/** Counts for the page subtitle. */
export function fleetSummary(rows: readonly FleetRow[]): {
  servers: number;
  security: number;
  reboot: number;
} {
  return {
    servers: rows.length,
    security: rows.filter((r) => r.security > 0).length,
    reboot: rows.filter((r) => r.rebootRequired).length,
  };
}

/** Result of {@link runLimited} per item. */
export type Settled<T> =
  { readonly ok: true; readonly value: T } | { readonly ok: false; readonly error: unknown };

/**
 * Runs `task` for every item with at most `limit` calls in flight and returns
 * the settled results in item order.
 */
export async function runLimited<I, T>(
  items: readonly I[],
  limit: number,
  task: (item: I) => Promise<T>,
): Promise<Settled<T>[]> {
  const results: Settled<T>[] = new Array(items.length);
  let next = 0;
  const worker = async () => {
    while (next < items.length) {
      const index = next++;
      try {
        results[index] = { ok: true, value: await task(items[index]) };
      } catch (error) {
        results[index] = { ok: false, error };
      }
    }
  };
  const workers = Array.from({ length: Math.max(1, Math.min(limit, items.length)) }, worker);
  await Promise.all(workers);
  return results;
}
