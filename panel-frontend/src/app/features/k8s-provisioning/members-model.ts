import { ServerStatus, type Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import { formatBytes } from '../../core/format';
import { isNodeName } from './net-validation';
import { TEXTE } from '../../i18n/texte';

/** Kubernetes role of a node (kubedist.RoleControlPlane / RoleWorker). */
export type NodeRole = 'control-plane' | 'worker';

/** Role values in display order. */
export const NODE_ROLES: readonly NodeRole[] = ['control-plane', 'worker'];

/** A selected server with its role. */
export interface MemberSelection {
  readonly serverId: string;
  readonly role: NodeRole;
}

/** A row of the server picker. */
export interface ServerPickRow {
  readonly id: string;
  readonly name: string;
  readonly online: boolean;
  /** "Ubuntu 24.04, amd64" or '' when the inventory is missing. */
  readonly system: string;
  /** "4 CPU, 8,0 GiB" or ''. */
  readonly resources: string;
  /** Why the server cannot be picked ('' = it can). */
  readonly disabledReason: string;
  /** Soft hint (offline), not blocking: the preflight reports it. */
  readonly note: string;
}

/**
 * Turns servers into picker rows, sorted by name. Servers listed in
 * `excludeIds` (members of the cluster already) are left out; servers whose
 * name is no valid Kubernetes node name cannot be picked.
 */
export function toServerPickRows(
  servers: readonly Server[],
  excludeIds: ReadonlySet<string>,
  locale: string,
): ServerPickRow[] {
  const T = TEXTE.k8sProvisioning.server;
  return servers
    .filter((s) => !excludeIds.has(s.id))
    .map((s) => {
      const inv = s.inventory;
      const online = s.status === ServerStatus.ONLINE;
      const system = inv
        ? [inv.osName || inv.osId, inv.osVersion, inv.arch].filter(Boolean).join(' ')
        : '';
      const resources = inv?.cpuCount
        ? T.ressourcen(inv.cpuCount, formatBytes(inv.memoryTotalBytes, locale))
        : '';
      return {
        id: s.id,
        name: s.name,
        online,
        system,
        resources,
        disabledReason: isNodeName(s.name) ? '' : T.ungueltigerName,
        note: online ? '' : T.offline,
      };
    })
    .sort((a, b) => a.name.localeCompare(b.name));
}

/** Problems of a member selection (empty = fine). */
export interface SelectionCheck {
  /** Blocking: the wizard cannot continue. */
  readonly errors: readonly string[];
  /** Advisory, e.g. an even number of control-plane servers. */
  readonly warnings: readonly string[];
}

/**
 * Checks a selection for a new cluster: at least one server, at least one
 * control-plane server, at most `maxNodes`. An even number of control-plane
 * servers is a warning (etcd quorum).
 */
export function checkSelection(
  members: readonly MemberSelection[],
  maxNodes: number,
  requireControlPlane = true,
): SelectionCheck {
  const T = TEXTE.k8sProvisioning.server;
  const errors: string[] = [];
  const warnings: string[] = [];
  const cps = members.filter((m) => m.role === 'control-plane').length;
  if (members.length === 0) {
    errors.push(T.keineAuswahl);
  } else if (requireControlPlane && cps === 0) {
    errors.push(T.keinControlPlane);
  }
  if (maxNodes > 0 && members.length > maxNodes) {
    errors.push(T.zuViele(maxNodes));
  }
  if (requireControlPlane && cps > 1 && cps % 2 === 0) {
    warnings.push(T.geradeAnzahl(cps));
  }
  return { errors, warnings };
}

/** Adds, removes or changes the role of a server in a selection (order kept). */
export function toggleMember(
  members: readonly MemberSelection[],
  serverId: string,
  selected: boolean,
  defaultRole: NodeRole,
): MemberSelection[] {
  const without = members.filter((m) => m.serverId !== serverId);
  return selected ? [...without, { serverId, role: defaultRole }] : without;
}

/** Sets the role of a selected server. */
export function setMemberRole(
  members: readonly MemberSelection[],
  serverId: string,
  role: NodeRole,
): MemberSelection[] {
  return members.map((m) => (m.serverId === serverId ? { ...m, role } : m));
}

/**
 * Default role of the next picked server: the first picked server becomes a
 * control-plane server, every further one a worker.
 */
export function nextDefaultRole(members: readonly MemberSelection[]): NodeRole {
  return members.some((m) => m.role === 'control-plane') ? 'worker' : 'control-plane';
}

/** German name of a role. */
export function roleText(role: string): string {
  return TEXTE.k8sProvisioning.rollen[role as NodeRole] ?? role;
}
