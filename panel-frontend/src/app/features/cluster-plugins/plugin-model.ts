import { ConnectError } from '@connectrpc/connect';
import type { ZBadgeStatus } from 'zenit-ui';
import {
  PluginHealthState,
  type CephOsd,
  type KeepalivedMember,
  type KeepalivedStatus,
  type PatroniMember,
  type PatroniStatus,
  type PluginMemberStatus,
  type PveNode,
  type RedisMaster,
} from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { errorMessage, isNetworkError } from '../../core/api/errors';
import { formatBytes, formatNumber } from '../../core/format';
import { TEXTE } from '../../i18n/texte';

/**
 * Pure view model of the cluster plugin status views: state badges, sorting
 * and row building. No Angular, so everything is unit-testable.
 */

const T = TEXTE.clusterPlugins;

/** Badge of a health state. */
export interface StateView {
  readonly badge: ZBadgeStatus;
  readonly text: string;
}

export function stateView(state: PluginHealthState): StateView {
  switch (state) {
    case PluginHealthState.HEALTHY:
      return { badge: 'success', text: T.zustand.gesund };
    case PluginHealthState.DEGRADED:
      return { badge: 'warning', text: T.zustand.beeintraechtigt };
    case PluginHealthState.CRITICAL:
      return { badge: 'danger', text: T.zustand.kritisch };
    case PluginHealthState.EMPTY:
      return { badge: 'neutral', text: T.zustand.leer };
    default:
      return { badge: 'neutral', text: T.zustand.unbekannt };
  }
}

/** Map server id → server name of the plugin members (for links). */
export function serverNames(members: readonly PluginMemberStatus[]): ReadonlyMap<string, string> {
  return new Map(members.map((m) => [m.serverId, m.serverName || m.serverId]));
}

/** Members with problems first, then by name. */
export function sortMembers(members: readonly PluginMemberStatus[]): PluginMemberStatus[] {
  return [...members].sort(
    (a, b) =>
      Number(a.healthy) - Number(b.healthy) ||
      (a.serverName || a.serverId).localeCompare(b.serverName || b.serverId),
  );
}

// ---- Proxmox VE

/** Offline nodes first, then by node id. */
export function sortPveNodes(nodes: readonly PveNode[]): PveNode[] {
  return [...nodes].sort(
    (a, b) => Number(a.online) - Number(b.online) || a.nodeId - b.nodeId || a.name.localeCompare(b.name),
  );
}

// ---- Ceph

/** One OSD row with the actions the current state allows. */
export interface OsdRow {
  readonly osd: CephOsd;
  /** "osd.<id>", also the confirmation name of a purge. */
  readonly name: string;
  readonly badge: ZBadgeStatus;
  readonly status: string;
  readonly weight: string;
  readonly canOut: boolean;
  readonly canIn: boolean;
  /** Only an OSD that is out can be purged (the panel checks safe-to-destroy). */
  readonly canPurge: boolean;
}

export function osdName(id: number): string {
  return `osd.${id}`;
}

export function osdRows(osds: readonly CephOsd[], locale: string): OsdRow[] {
  return [...osds]
    .sort((a, b) => Number(a.up && a.in) - Number(b.up && b.in) || a.id - b.id)
    .map((osd) => ({
      osd,
      name: osdName(osd.id),
      badge: !osd.up ? 'danger' : !osd.in ? 'warning' : 'success',
      status: `${osd.up ? T.ceph.up : T.ceph.down} · ${osd.in ? T.ceph.in : T.ceph.out}`,
      weight: formatNumber(osd.crushWeight, locale),
      canOut: osd.in,
      canIn: !osd.in,
      canPurge: !osd.in,
    }));
}

/** Badge of the Ceph health string (HEALTH_OK, HEALTH_WARN, HEALTH_ERR). */
export function cephHealthBadge(health: string): ZBadgeStatus {
  switch (health) {
    case 'HEALTH_OK':
      return 'success';
    case 'HEALTH_WARN':
      return 'warning';
    case 'HEALTH_ERR':
      return 'danger';
    default:
      return 'neutral';
  }
}

/** "used of total" or "–" without capacity data. */
export function cephCapacity(used: bigint, total: bigint, locale: string): { text: string; percent: number | undefined } {
  if (total <= 0n) {
    return { text: '–', percent: undefined };
  }
  const percent = Math.round((Number(used) / Number(total)) * 1000) / 10;
  return { text: T.ceph.speicherWert(formatBytes(used, locale), formatBytes(total, locale)), percent };
}

// ---- keepalived

/** One VIP row: holders by name; none or several holders are a problem. */
export interface VipRow {
  readonly address: string;
  readonly instance: string;
  readonly vrid: number;
  readonly iface: string;
  readonly holders: string;
  readonly badge: ZBadgeStatus;
  readonly problem: string;
}

export function vipRows(status: KeepalivedStatus, names: ReadonlyMap<string, string>): VipRow[] {
  return status.vips.map((v) => {
    const holders = v.holderServerIds.map((id) => names.get(id) ?? id);
    const problem = holders.length === 0 ? T.keepalived.keinHalter : holders.length > 1 ? T.keepalived.splitBrain : '';
    return {
      address: v.address,
      instance: v.instance,
      vrid: v.virtualRouterId,
      iface: v.interface,
      holders: holders.length === 0 ? T.keepalived.keinHalter : holders.join(', '),
      badge: holders.length === 1 ? 'success' : 'danger',
      problem,
    };
  });
}

/** Members by descending priority (the expected VIP holder first). */
export function sortKeepalivedMembers(members: readonly KeepalivedMember[]): KeepalivedMember[] {
  return [...members].sort((a, b) => b.priority - a.priority || a.serverName.localeCompare(b.serverName));
}

// ---- Patroni

/** Leader first, then replicas by name. */
export function sortPatroniMembers(status: PatroniStatus): PatroniMember[] {
  return [...status.members].sort(
    (a, b) =>
      Number(b.name === status.leader) - Number(a.name === status.leader) || a.name.localeCompare(b.name),
  );
}

/** Running members that can become leader (not the current leader). */
export function patroniCandidates(status: PatroniStatus): string[] {
  return sortPatroniMembers(status)
    .filter((m) => m.name !== status.leader && isRunning(m.state))
    .map((m) => m.name);
}

export function isRunning(state: string): boolean {
  return state === 'running' || state === 'streaming';
}

export function patroniStateBadge(m: PatroniMember, leader: string, lagWarn: number): ZBadgeStatus {
  if (!isRunning(m.state)) {
    return 'danger';
  }
  if (m.name !== leader && Number(m.lagBytes) > lagWarn) {
    return 'warning';
  }
  return 'success';
}

// ---- Redis Sentinel

export function redisMasterBadge(m: RedisMaster): ZBadgeStatus {
  if (m.flags.includes('o_down') || !m.ok) {
    return 'danger';
  }
  if (m.flags.includes('s_down') || !m.quorumOk || m.numReplicas === 0) {
    return 'warning';
  }
  return 'success';
}

/** "ip:port", IPv6 in brackets. */
export function hostPort(ip: string, port: number): string {
  if (!ip) {
    return '–';
  }
  return ip.includes(':') ? `[${ip}]:${port}` : `${ip}:${port}`;
}

/** Error of a plugin action: the generic text plus the panel's own reason. */
export interface ActionErrorView {
  readonly message: string;
  /** Raw panel message (e.g. "osd.3 is not safe to destroy"); empty if none. */
  readonly detail: string;
}

export function actionError(err: unknown): ActionErrorView {
  const detail = err instanceof ConnectError && !isNetworkError(err) ? err.rawMessage : '';
  return { message: errorMessage(err), detail };
}
