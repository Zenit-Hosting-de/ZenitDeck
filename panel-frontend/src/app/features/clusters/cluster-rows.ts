import type { ZBadgeStatus } from 'zenit-ui';
import {
  ClusterHealthState,
  type ClusterHealth,
  type ClusterMember,
  type DriftEntry,
  type LogicalCluster,
  type MemberHealth,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { formatDateTime, formatPercent, toDate } from '../../core/format';
import { statusView, type StatusView } from '../../core/server-status';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.cluster;

/** Badge colour and word; the word always accompanies the colour. */
export interface BadgeView {
  readonly badge: ZBadgeStatus;
  readonly text: string;
}

/** Badge of a cluster health state. */
export function healthView(state: ClusterHealthState | undefined): BadgeView {
  switch (state) {
    case ClusterHealthState.HEALTHY:
      return { badge: 'success', text: T.zustand.gesund };
    case ClusterHealthState.DEGRADED:
      return { badge: 'warning', text: T.zustand.beeintraechtigt };
    case ClusterHealthState.CRITICAL:
      return { badge: 'danger', text: T.zustand.kritisch };
    case ClusterHealthState.EMPTY:
      return { badge: 'neutral', text: T.zustand.leer };
    default:
      return { badge: 'neutral', text: T.zustand.unbekannt };
  }
}

/** Human readable cluster type. */
export function typeLabel(type: string): string {
  return T.typen[type || 'generic'] ?? type;
}

/** Health of one cluster as the list knows it. */
export type HealthResult =
  | { readonly state: 'loading' }
  | { readonly state: 'ok'; readonly health: ClusterHealth }
  | { readonly state: 'error' };

/** A cluster prepared for the list. */
export interface ClusterRow {
  readonly id: string;
  readonly name: string;
  readonly description: string;
  readonly type: string;
  readonly memberCount: number;
  readonly loading: boolean;
  readonly failed: boolean;
  readonly online: number;
  readonly total: number;
  readonly health: BadgeView;
  readonly alerts: number;
  readonly maintenance: number;
  /** Rank for sorting by health, worst first. */
  readonly severity: number;
}

const SEVERITY: Readonly<Record<number, number>> = {
  [ClusterHealthState.CRITICAL]: 0,
  [ClusterHealthState.DEGRADED]: 1,
  [ClusterHealthState.UNSPECIFIED]: 2,
  [ClusterHealthState.HEALTHY]: 3,
  [ClusterHealthState.EMPTY]: 4,
};

/** Combines clusters with their health; unknown health keeps the counts of ListClusters. */
export function toClusterRows(
  clusters: readonly LogicalCluster[],
  health: ReadonlyMap<string, HealthResult>,
): ClusterRow[] {
  return clusters.map((c) => {
    const h = health.get(c.id) ?? { state: 'loading' as const };
    const data = h.state === 'ok' ? h.health : undefined;
    return {
      id: c.id,
      name: c.name,
      description: c.description,
      type: typeLabel(c.type),
      memberCount: c.memberCount,
      loading: h.state === 'loading',
      failed: h.state === 'error',
      online: data?.membersOnline ?? 0,
      total: data?.membersTotal ?? c.memberCount,
      health: data ? healthView(data.state) : healthView(undefined),
      alerts: data?.alertsFiring ?? 0,
      maintenance: data?.membersInMaintenance ?? 0,
      severity: SEVERITY[data?.state ?? ClusterHealthState.UNSPECIFIED] ?? 2,
    };
  });
}

/** Sorts the list: worst health first, then by name. */
export function sortClusterRows(rows: readonly ClusterRow[]): ClusterRow[] {
  return [...rows].sort((a, b) => a.severity - b.severity || a.name.localeCompare(b.name));
}

/** A member prepared for the members table. */
export interface MemberRow {
  readonly serverId: string;
  readonly name: string;
  readonly roles: readonly string[];
  readonly status: StatusView;
  readonly connected: boolean;
  readonly inMaintenance: boolean;
  readonly maintenanceText: string;
  readonly hasMetrics: boolean;
  readonly cpu: string;
  readonly memory: string;
  readonly disk: string;
  readonly alerts: number;
  readonly drifted: number;
}

/** Combines members (GetCluster) with their health (GetClusterHealth). */
export function toMemberRows(
  members: readonly ClusterMember[],
  health: readonly MemberHealth[],
  now: Date,
  locale: string,
): MemberRow[] {
  const byId = new Map(health.map((h) => [h.serverId, h]));
  return members
    .map((m) => {
      const h = byId.get(m.serverId);
      const until = toDate(m.maintenanceUntil);
      const inMaintenance = (until !== undefined && until > now) || h?.inMaintenance === true;
      return {
        serverId: m.serverId,
        name: m.serverName || m.serverId,
        roles: m.roles,
        status: statusView(m.status),
        connected: m.connected,
        inMaintenance,
        maintenanceText:
          inMaintenance && until
            ? T.mitglieder.wartungBis(formatDateTime(until, locale), m.maintenanceReason)
            : '',
        hasMetrics: h?.hasMetrics === true,
        cpu: h?.hasMetrics ? formatPercent(h.cpuPercent, locale) : '–',
        memory: h?.hasMetrics ? formatPercent(h.memPercent, locale) : '–',
        disk: h?.hasMetrics ? formatPercent(h.diskPercent, locale) : '–',
        alerts: h?.alertsFiring ?? 0,
        drifted: h?.driftedItems ?? 0,
      };
    })
    .sort((a, b) => a.name.localeCompare(b.name));
}

/** Drift state of one (item, member) pair. */
export type DriftState = 'inSync' | 'drift' | 'error';

/** Filter of the drift table. */
export type DriftFilter = 'all' | 'drift' | 'error';

/** One difference, prepared for display. */
export interface DiffView {
  readonly path: string;
  readonly expected: string;
  readonly actual: string;
  readonly label: string;
}

/** A drift entry prepared for the table. */
export interface DriftRow {
  readonly key: string;
  readonly serverId: string;
  readonly serverName: string;
  readonly itemId: string;
  readonly itemName: string;
  readonly kind: string;
  readonly state: DriftState;
  readonly badge: BadgeView;
  readonly stale: boolean;
  readonly error: string;
  readonly diffs: readonly DiffView[];
  readonly checkedText: string;
  readonly checkedIso: string;
}

/** Drift state of an entry. */
export function driftState(entry: DriftEntry): DriftState {
  if (entry.error) {
    return 'error';
  }
  return entry.inSync ? 'inSync' : 'drift';
}

const STATE_ORDER: Readonly<Record<DriftState, number>> = { error: 0, drift: 1, inSync: 2 };

/** Converts drift entries: errors first, then drift, then in sync; by server and item. */
export function toDriftRows(entries: readonly DriftEntry[], locale: string): DriftRow[] {
  const D = T.drift;
  return entries
    .map((e) => {
      const state = driftState(e);
      const checked = toDate(e.checkedAt);
      const badge: BadgeView =
        state === 'error'
          ? { badge: 'danger', text: D.fehler }
          : state === 'drift'
            ? { badge: 'warning', text: D.abweichung }
            : { badge: 'success', text: D.synchron };
      return {
        key: `${e.serverId}/${e.itemId}`,
        serverId: e.serverId,
        serverName: e.serverName || e.serverId,
        itemId: e.itemId,
        itemName: e.itemName || e.itemId,
        kind: e.kind,
        state,
        badge,
        stale: e.stale,
        error: e.error,
        diffs: e.diffs.map((d) => ({
          path: d.path,
          expected: d.expected,
          actual: d.actual,
          label: D.unterschiedLabel(d.path, d.expected, d.actual),
        })),
        checkedText: checked ? formatDateTime(checked, locale) : '–',
        checkedIso: checked?.toISOString() ?? '',
      };
    })
    .sort(
      (a, b) =>
        STATE_ORDER[a.state] - STATE_ORDER[b.state] ||
        a.serverName.localeCompare(b.serverName) ||
        a.itemName.localeCompare(b.itemName),
    );
}

/** Applies the drift filter. */
export function filterDriftRows(rows: readonly DriftRow[], filter: DriftFilter): DriftRow[] {
  return filter === 'all' ? [...rows] : rows.filter((r) => r.state === filter);
}

/** Server ids with drift or an error, for a targeted reconcile. */
export function driftedServerIds(rows: readonly DriftRow[]): string[] {
  return [...new Set(rows.filter((r) => r.state !== 'inSync').map((r) => r.serverId))];
}

/** Runs `fn` for every id with at most `limit` calls at a time; results keep their order. */
export async function mapLimited<T, R>(
  items: readonly T[],
  limit: number,
  fn: (item: T) => Promise<R>,
): Promise<PromiseSettledResult<R>[]> {
  const results: PromiseSettledResult<R>[] = new Array(items.length);
  let next = 0;
  const worker = async () => {
    while (next < items.length) {
      const i = next++;
      try {
        results[i] = { status: 'fulfilled', value: await fn(items[i]) };
      } catch (reason) {
        results[i] = { status: 'rejected', reason };
      }
    }
  };
  await Promise.all(Array.from({ length: Math.max(1, Math.min(limit, items.length)) }, worker));
  return results;
}
