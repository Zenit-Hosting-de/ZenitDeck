import type { ZBadgeStatus } from 'zenit-ui';
import {
  K8sAgentMode,
  K8sClusterStatus,
  type GetK8sClusterResponse,
  type K8sCluster,
  type K8sRoleBinding,
  type KubeconfigToken,
} from '../../../gen/zenitdeck/api/v1/kubernetes_pb';
import { formatDateTime, formatRelative, toDate } from '../../core/format';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.kubernetes;

/**
 * Pure view logic of the Kubernetes feature: badges, labels and the rows of
 * the tables. Kept apart from the components so it can be tested without
 * a DOM.
 */

/** Badge colour and word; the word always accompanies the colour. */
export interface BadgeView {
  readonly badge: ZBadgeStatus;
  readonly text: string;
}

/** Badge of a cluster status. */
export function clusterStatusView(status: K8sClusterStatus): BadgeView {
  switch (status) {
    case K8sClusterStatus.ONLINE:
      return { badge: 'success', text: T.status.online };
    case K8sClusterStatus.DEGRADED:
      return { badge: 'warning', text: T.status.degraded };
    case K8sClusterStatus.OFFLINE:
      return { badge: 'danger', text: T.status.offline };
    case K8sClusterStatus.PENDING:
      return { badge: 'info', text: T.status.pending };
    default:
      return { badge: 'neutral', text: T.status.unbekannt };
  }
}

/** Sort weight of a status: the clusters needing attention come first. */
const STATUS_ORDER: Readonly<Record<number, number>> = {
  [K8sClusterStatus.OFFLINE]: 0,
  [K8sClusterStatus.DEGRADED]: 1,
  [K8sClusterStatus.PENDING]: 2,
  [K8sClusterStatus.UNSPECIFIED]: 3,
  [K8sClusterStatus.ONLINE]: 4,
};

/** German name of an agent mode. */
export function modeLabel(mode: K8sAgentMode): string {
  switch (mode) {
    case K8sAgentMode.FULL:
      return T.modus.full;
    case K8sAgentMode.READONLY:
      return T.modus.readonly;
    default:
      return T.modus.unbekannt;
  }
}

/** "Importiert"/"Erstellt"; unknown values are shown as they are. */
export function originLabel(origin: string): string {
  return T.herkunft[origin] ?? (origin || T.unbekannt);
}

/** "k3s", "RKE2", …; unknown values are shown as they are. */
export function distributionLabel(distribution: string): string {
  return T.distribution[distribution] ?? (distribution || T.unbekannt);
}

/** "Verbunden", "vor 5 Minuten" or "Noch nie". */
export function agentSeenText(cluster: K8sCluster, now: Date, locale: string): string {
  if (cluster.agentConnected) {
    return T.verbundenJetzt;
  }
  const seen = toDate(cluster.lastSeenAt);
  return seen ? formatRelative(seen, now, locale) : T.nie;
}

/** True once the cluster agent of an import has registered. */
export function agentRegistered(cluster: K8sCluster | undefined): boolean {
  if (!cluster) {
    return false;
  }
  return (
    cluster.agentConnected ||
    cluster.status === K8sClusterStatus.ONLINE ||
    cluster.status === K8sClusterStatus.DEGRADED
  );
}

/** One row of the cluster list. */
export interface ClusterRow {
  readonly id: string;
  readonly name: string;
  readonly origin: string;
  readonly distribution: string;
  readonly version: string;
  readonly mode: string;
  readonly status: BadgeView;
  readonly nodes: string;
  readonly nodesLabel: string;
  readonly agentSeen: string;
  /** Absolute time of the last contact, for the tooltip; empty if unknown. */
  readonly agentSeenAt: string;
  readonly sortKey: number;
}

export function toClusterRow(c: K8sCluster, now: Date, locale: string): ClusterRow {
  const seen = toDate(c.lastSeenAt);
  const known = c.status !== K8sClusterStatus.PENDING;
  return {
    id: c.id,
    name: c.name,
    origin: originLabel(c.origin),
    distribution: distributionLabel(c.distribution),
    version: c.version || T.unbekannt,
    mode: modeLabel(c.mode),
    status: clusterStatusView(c.status),
    nodes: known ? T.nodesBereit(c.readyNodeCount, c.nodeCount) : T.unbekannt,
    nodesLabel: T.nodesLabel(c.readyNodeCount, c.nodeCount),
    agentSeen: agentSeenText(c, now, locale),
    agentSeenAt: seen ? formatDateTime(seen, locale) : '',
    sortKey: STATUS_ORDER[c.status] ?? 3,
  };
}

/** Rows of the cluster list: attention first, then by name. */
export function toClusterRows(
  clusters: readonly K8sCluster[],
  now: Date,
  locale: string,
): ClusterRow[] {
  return clusters
    .map((c) => toClusterRow(c, now, locale))
    .sort((a, b) => a.sortKey - b.sortKey || a.name.localeCompare(b.name));
}

/** A link suggestion for a node without server. */
export interface SuggestionView {
  readonly serverId: string;
  readonly serverName: string;
  readonly role: string;
  readonly text: string;
}

/** One row of the node table: linked membership or unlinked node. */
export interface NodeRow {
  readonly nodeName: string;
  /** Empty for nodes without ZenitDeck server. */
  readonly serverId: string;
  readonly serverName: string;
  readonly role: string;
  readonly since: string;
  readonly suggestion: SuggestionView | undefined;
}

/** Name of a membership role ("Control Plane"); unknown values as they are. */
export function nodeRoleLabel(role: string): string {
  return T.nodes.rollen[role] ?? (role || T.unbekannt);
}

/**
 * Rows of the node table: linked nodes (memberships) first, then the nodes
 * without server with their link suggestion, each group by node name.
 */
export function toNodeRows(res: GetK8sClusterResponse, locale: string): NodeRow[] {
  const linked: NodeRow[] = res.memberships.map((m) => {
    const joined = toDate(m.joinedAt);
    return {
      nodeName: m.nodeName,
      serverId: m.serverId,
      serverName: m.serverName,
      role: nodeRoleLabel(m.role),
      since: joined ? formatDateTime(joined, locale) : T.unbekannt,
      suggestion: undefined,
    };
  });
  const linkedNodes = new Set(res.memberships.map((m) => m.nodeName));
  const suggestions = new Map(res.suggestions.map((s) => [s.nodeName, s]));
  const unlinked: NodeRow[] = [...new Set(res.unlinkedNodes)]
    .filter((n) => !linkedNodes.has(n))
    .map((nodeName) => {
      const s = suggestions.get(nodeName);
      return {
        nodeName,
        serverId: '',
        serverName: '',
        role: s ? nodeRoleLabel(s.role) : T.unbekannt,
        since: '',
        suggestion: s
          ? {
              serverId: s.serverId,
              serverName: s.serverName,
              role: s.role,
              text: T.nodes.vorschlag(s.serverName, T.nodes.quelle[s.matchedBy] ?? s.matchedBy),
            }
          : undefined,
      };
    });
  const byName = (a: NodeRow, b: NodeRow) => a.nodeName.localeCompare(b.nodeName);
  return [...linked.sort(byName), ...unlinked.sort(byName)];
}

/** State of a kubeconfig token. */
export type TokenState = 'aktiv' | 'abgelaufen' | 'widerrufen';

export function tokenState(token: KubeconfigToken, now: Date): TokenState {
  if (toDate(token.revokedAt)) {
    return 'widerrufen';
  }
  const expires = toDate(token.expiresAt);
  return expires && expires.getTime() <= now.getTime() ? 'abgelaufen' : 'aktiv';
}

const TOKEN_BADGE: Readonly<Record<TokenState, ZBadgeStatus>> = {
  aktiv: 'success',
  abgelaufen: 'neutral',
  widerrufen: 'danger',
};

/** One row of the token list. */
export interface TokenRow {
  readonly id: string;
  readonly name: string;
  readonly username: string;
  readonly clusterId: string;
  readonly clusterName: string;
  readonly created: string;
  readonly expires: string;
  readonly expiresRelative: string;
  readonly lastUsed: string;
  readonly state: TokenState;
  readonly status: BadgeView;
  readonly revocable: boolean;
}

export function toTokenRows(
  tokens: readonly KubeconfigToken[],
  now: Date,
  locale: string,
): TokenRow[] {
  const createdMs = (t: KubeconfigToken) => toDate(t.createdAt)?.getTime() ?? 0;
  return [...tokens]
    .sort((a, b) => createdMs(b) - createdMs(a))
    .map((t) => {
      const state = tokenState(t, now);
      const created = toDate(t.createdAt);
      const expires = toDate(t.expiresAt);
      const used = toDate(t.lastUsedAt);
      return {
        id: t.id,
        name: t.name || T.tokens.ohneName,
        username: t.username,
        clusterId: t.clusterId,
        clusterName: t.clusterName || t.clusterId,
        created: created ? formatDateTime(created, locale) : T.unbekannt,
        expires: expires ? formatDateTime(expires, locale) : T.unbekannt,
        expiresRelative: expires ? formatRelative(expires, now, locale) : '',
        lastUsed: used ? formatRelative(used, now, locale) : T.tokens.nieGenutzt,
        state,
        status: { badge: TOKEN_BADGE[state], text: T.tokens.zustand[state] },
        revocable: state === 'aktiv',
      };
    });
}

/** "Rolle Operator" or "Benutzer ada". */
export function subjectLabel(b: Pick<K8sRoleBinding, 'subjectKind' | 'subject'>): string {
  return b.subjectKind === 'role'
    ? T.rbac.subjektRolle(T.rbac.rollen[b.subject] ?? b.subject)
    : T.rbac.subjektBenutzer(b.subject);
}

/** One binding row of the RBAC table. */
export interface BindingRow {
  /** Empty for the built-in defaults. */
  readonly id: string;
  readonly subject: string;
  readonly clusterRole: string;
  readonly kubernetesSubject: string;
  readonly isDefault: boolean;
  readonly source: string;
}

/** The bindings of one scope (cluster wide or one namespace). */
export interface BindingGroup {
  /** Empty: cluster wide. */
  readonly namespace: string;
  readonly title: string;
  readonly rows: readonly BindingRow[];
}

const ROLE_ORDER: Readonly<Record<string, number>> = { admin: 0, operator: 1, readonly: 2 };

/**
 * Groups the bindings per scope: cluster wide first, then the namespaces in
 * alphabetical order. Inside a group roles come before users (admin,
 * operator, readonly), defaults before own bindings of the same subject.
 */
export function toBindingGroups(bindings: readonly K8sRoleBinding[]): BindingGroup[] {
  const groups = new Map<string, K8sRoleBinding[]>();
  for (const b of bindings) {
    const list = groups.get(b.namespace) ?? [];
    list.push(b);
    groups.set(b.namespace, list);
  }
  const rank = (b: K8sRoleBinding) =>
    b.subjectKind === 'role' ? (ROLE_ORDER[b.subject] ?? 3) : 10;
  return [...groups.keys()]
    .sort((a, b) => (a === '' ? -1 : b === '' ? 1 : a.localeCompare(b)))
    .map((namespace) => ({
      namespace,
      title: namespace ? T.rbac.gruppeNamespace(namespace) : T.rbac.gruppeCluster,
      rows: (groups.get(namespace) ?? [])
        .slice()
        .sort(
          (a, b) =>
            rank(a) - rank(b) ||
            a.subject.localeCompare(b.subject) ||
            Number(b.isDefault) - Number(a.isDefault) ||
            a.clusterRole.localeCompare(b.clusterRole),
        )
        .map((b) => ({
          id: b.id,
          subject: subjectLabel(b),
          clusterRole: b.clusterRole,
          kubernetesSubject: b.kubernetesSubject,
          isDefault: b.isDefault,
          source: b.isDefault ? T.rbac.standard : T.rbac.eigene,
        })),
    }));
}

/**
 * File name of a downloaded kubeconfig: the cluster name reduced to
 * `[a-z0-9-]` plus the configured suffix ("prod-kubeconfig.yaml").
 */
export function kubeconfigFileName(clusterName: string, suffix: string): string {
  const base = clusterName
    .toLowerCase()
    .replace(/[^a-z0-9-]+/g, '-')
    .replace(/^-+|-+$/g, '');
  return `${base || 'cluster'}${suffix}`;
}

/** The `zdk_` token inside a kubeconfig, or '' when there is none. */
export function kubeconfigToken(yaml: string): string {
  return /\btoken:\s*["']?(zdk_[A-Za-z0-9_-]+)/.exec(yaml)?.[1] ?? '';
}
