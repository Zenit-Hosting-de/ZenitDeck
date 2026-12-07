import type { ZBadgeStatus } from 'zenit-ui';
import type {
  K8sNodeConditionItem,
  K8sNodeItem,
  K8sNodePodItem,
  K8sNodeTaintItem,
} from '../../../gen/zenitdeck/api/v1/k8snodes_pb';
import {
  formatBytes,
  formatDateTime,
  formatNumber,
  formatPercent,
  formatRelative,
  toDate,
} from '../../core/format';
import type { LabelRow } from '../../shared/label-editor/labels';
import type { NodeLabelSettings, NodeTaintSettings } from './k8s-nodes-settings';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sNodes;

/**
 * Pure view logic of the node management: badges, rows, usage figures and
 * the validation and diff of labels and taints. Kept apart from the
 * components so it can be tested without a DOM.
 */

/** Badge colour and word; the word always accompanies the colour. */
export interface BadgeView {
  readonly badge: ZBadgeStatus;
  readonly text: string;
}

/** A usage figure for `app-ph-usage-meter`. */
export interface UsageView {
  readonly text: string;
  /** 0–100 or null (no bar). */
  readonly percent: number | null;
  readonly sub: string;
}

/** One row of the node table. */
export interface NodeRow {
  readonly name: string;
  readonly roles: string;
  readonly status: BadgeView;
  /** Conditions other than Ready that are not in their healthy state, e.g. "DiskPressure". */
  readonly problems: readonly string[];
  readonly version: string;
  readonly cpu: UsageView | undefined;
  readonly memory: UsageView | undefined;
  readonly serverId: string;
  readonly serverName: string;
  readonly serverOnline: boolean;
  readonly schedulable: boolean;
  /** Text searched by the filter (lower case). */
  readonly search: string;
}

/** Ready state of a node, cordon shown separately. */
export function nodeStatusView(node: Pick<K8sNodeItem, 'ready' | 'conditions'>): BadgeView {
  if (node.ready) {
    return { badge: 'success', text: T.status.bereit };
  }
  const ready = node.conditions.find((c) => c.type === 'Ready');
  if (!ready || ready.status === 'Unknown') {
    return { badge: 'neutral', text: T.status.unbekannt };
  }
  return { badge: 'danger', text: T.status.nichtBereit };
}

/** Role names of a node; a node without role label counts as worker. */
export function rolesText(roles: readonly string[]): string {
  return roles.length > 0 ? [...roles].sort().join(', ') : T.keineRolle;
}

/**
 * True when a condition is in its unhealthy state: Ready must be True, every
 * other known condition (pressures, NetworkUnavailable) must be False.
 */
export function conditionUnhealthy(c: Pick<K8sNodeConditionItem, 'type' | 'status'>): boolean {
  if (c.type === 'Ready') {
    return c.status !== 'True';
  }
  return c.status === 'True' || c.status === 'Unknown';
}

/** Badge of a condition: healthy green, unhealthy red (Ready) or yellow. */
export function conditionView(c: Pick<K8sNodeConditionItem, 'type' | 'status'>): BadgeView {
  const text = T.bedingung[c.status] ?? c.status;
  if (!conditionUnhealthy(c)) {
    return { badge: 'success', text };
  }
  if (c.status === 'Unknown') {
    return { badge: 'neutral', text };
  }
  return { badge: c.type === 'Ready' ? 'danger' : 'warning', text };
}

/** Clamps to 0–100; non-finite gives null. */
function percentOrNull(value: number): number | null {
  return Number.isFinite(value) ? Math.min(100, Math.max(0, value)) : null;
}

/** Formats CPU cores, e.g. "1,5". */
export function formatCores(cores: number, locale: string): string {
  return formatNumber(Math.round(cores * 100) / 100, locale);
}

/** CPU usage vs allocatable, or undefined without metrics. */
export function cpuUsage(node: K8sNodeItem, locale: string): UsageView | undefined {
  const usage = node.usage;
  if (!usage) {
    return undefined;
  }
  const alloc = node.allocatable?.cpuCores ?? 0;
  const percent = alloc > 0 ? (usage.cpuCores / alloc) * 100 : usage.cpuPercent;
  return {
    text: formatPercent(percent, locale),
    percent: percentOrNull(percent),
    sub: T.nutzungSub(formatCores(usage.cpuCores, locale), T.kerne(formatCores(alloc, locale))),
  };
}

/** Memory usage vs allocatable, or undefined without metrics. */
export function memoryUsage(node: K8sNodeItem, locale: string): UsageView | undefined {
  const usage = node.usage;
  if (!usage) {
    return undefined;
  }
  const alloc = Number(node.allocatable?.memoryBytes ?? 0n);
  const used = Number(usage.memoryBytes);
  const percent = alloc > 0 ? (used / alloc) * 100 : usage.memoryPercent;
  return {
    text: formatPercent(percent, locale),
    percent: percentOrNull(percent),
    sub: T.nutzungSub(formatBytes(used, locale), formatBytes(alloc, locale)),
  };
}

/** Names of unhealthy conditions other than Ready. */
export function problemConditions(node: Pick<K8sNodeItem, 'conditions'>): string[] {
  return node.conditions
    .filter((c) => c.type !== 'Ready' && conditionUnhealthy(c))
    .map((c) => c.type);
}

/** Converts a node into a table row. */
export function toNodeRow(node: K8sNodeItem, locale: string): NodeRow {
  const roles = rolesText(node.roles);
  const server = node.server;
  return {
    name: node.name,
    roles,
    status: nodeStatusView(node),
    problems: problemConditions(node),
    version: node.kubeletVersion,
    cpu: cpuUsage(node, locale),
    memory: memoryUsage(node, locale),
    serverId: server?.serverId ?? '',
    serverName: server?.serverName ?? '',
    serverOnline: server?.status === 'online',
    schedulable: !node.unschedulable,
    search: [node.name, roles, server?.serverName ?? '', node.internalIp, node.kubeletVersion]
      .join(' ')
      .toLowerCase(),
  };
}

/** Sort weight: not ready first, then cordoned, then by name. */
function rowWeight(row: NodeRow): number {
  if (row.status.badge !== 'success') {
    return 0;
  }
  return row.schedulable ? 2 : 1;
}

/** Rows sorted for display: nodes needing attention first. */
export function toNodeRows(nodes: readonly K8sNodeItem[], locale: string): NodeRow[] {
  return nodes
    .map((n) => toNodeRow(n, locale))
    .sort((a, b) => rowWeight(a) - rowWeight(b) || a.name.localeCompare(b.name));
}

/** Rows whose name, roles, server, IP or version contain every word of `text`. */
export function filterNodeRows(rows: readonly NodeRow[], text: string): NodeRow[] {
  const words = text
    .toLowerCase()
    .split(/\s+/)
    .filter((w) => w);
  return words.length === 0
    ? [...rows]
    : rows.filter((r) => words.every((w) => r.search.includes(w)));
}

/** One row of the conditions table. */
export interface ConditionRow {
  readonly type: string;
  readonly status: BadgeView;
  readonly reason: string;
  readonly message: string;
  readonly since: string;
  readonly sinceExact: string;
}

/** Conditions with Ready first, then the unhealthy ones, then by type. */
export function toConditionRows(
  conditions: readonly K8sNodeConditionItem[],
  now: Date,
  locale: string,
): ConditionRow[] {
  const weight = (c: K8sNodeConditionItem) =>
    c.type === 'Ready' ? 0 : conditionUnhealthy(c) ? 1 : 2;
  return [...conditions]
    .sort((a, b) => weight(a) - weight(b) || a.type.localeCompare(b.type))
    .map((c) => {
      const since = toDate(c.lastTransitionTime);
      return {
        type: c.type,
        status: conditionView(c),
        reason: c.reason,
        message: c.message,
        since: since ? formatRelative(since, now, locale) : T.unbekannt,
        sinceExact: since ? formatDateTime(since, locale) : '',
      };
    });
}

/** One row of the pods table. */
export interface PodRow {
  readonly key: string;
  readonly namespace: string;
  readonly name: string;
  readonly phase: BadgeView;
  readonly ready: string;
  readonly restarts: number;
  readonly owner: string;
  readonly started: string;
}

/** Badge of a pod: the waiting reason (CrashLoopBackOff …) beats the phase. */
export function podPhaseView(pod: Pick<K8sNodePodItem, 'phase' | 'reason' | 'ready'>): BadgeView {
  const phase = T.podPhase[pod.phase] ?? pod.phase;
  if (pod.reason) {
    return { badge: pod.phase === 'Succeeded' ? 'neutral' : 'danger', text: pod.reason };
  }
  switch (pod.phase) {
    case 'Running':
      return { badge: pod.ready ? 'success' : 'warning', text: phase };
    case 'Pending':
      return { badge: 'info', text: phase };
    case 'Failed':
      return { badge: 'danger', text: phase };
    default:
      return { badge: 'neutral', text: phase || T.podPhase['Unknown'] };
  }
}

/** Pods sorted by namespace and name. */
export function toPodRows(pods: readonly K8sNodePodItem[], now: Date, locale: string): PodRow[] {
  return [...pods]
    .sort((a, b) => a.namespace.localeCompare(b.namespace) || a.name.localeCompare(b.name))
    .map((p) => {
      const created = toDate(p.createdAt);
      return {
        key: `${p.namespace}/${p.name}`,
        namespace: p.namespace,
        name: p.name,
        phase: podPhaseView(p),
        ready: p.ready ? T.bedingung['True'] : T.bedingung['False'],
        restarts: p.restarts,
        owner: p.ownerKind ? `${p.ownerKind}/${p.ownerName}` : '',
        started: created ? formatRelative(created, now, locale) : T.unbekannt,
      };
    });
}

/** Figures the drain dialog shows about the affected pods. */
export interface DrainImpact {
  readonly pods: number;
  readonly emptyDir: number;
  readonly unmanaged: number;
}

/** Pods a drain would evict (DaemonSet and mirror pods stay). */
export function drainImpact(pods: readonly K8sNodePodItem[]): DrainImpact {
  const evicted = pods.filter(
    (p) =>
      !p.mirror && p.ownerKind !== 'DaemonSet' && p.phase !== 'Succeeded' && p.phase !== 'Failed',
  );
  return {
    pods: evicted.length,
    emptyDir: evicted.filter((p) => p.usesEmptyDir).length,
    unmanaged: evicted.filter((p) => !p.ownerKind).length,
  };
}

// --- Labels -----------------------------------------------------------------

/** True if Kubernetes manages the key, so the user may not change it. */
export function isProtectedLabel(key: string, settings: NodeLabelSettings): boolean {
  if (settings.allowedPrefixes.some((p) => key.startsWith(p))) {
    return false;
  }
  if (settings.protectedPrefixes.some((p) => key.startsWith(p))) {
    return true;
  }
  const slash = key.indexOf('/');
  if (slash < 0) {
    return false;
  }
  const prefix = key.slice(0, slash + 1);
  return settings.protectedDomainSuffixes.some((s) => prefix.endsWith(s));
}

/** Labels split into the read-only ones and the editable rows, sorted by key. */
export function splitLabels(
  labels: Readonly<Record<string, string>>,
  settings: NodeLabelSettings,
): { readonly protectedLabels: LabelRow[]; readonly editable: LabelRow[] } {
  const rows = Object.keys(labels)
    .sort((a, b) => a.localeCompare(b))
    .map((key) => ({ key, value: labels[key] ?? '' }));
  return {
    protectedLabels: rows.filter((r) => isProtectedLabel(r.key, settings)),
    editable: rows.filter((r) => !isProtectedLabel(r.key, settings)),
  };
}

/** German error of a label key, or '' when valid. */
export function labelKeyError(key: string, settings: NodeLabelSettings): string {
  const k = key.trim();
  if (k === '') {
    return '';
  }
  const slash = k.indexOf('/');
  if (
    !new RegExp(settings.keyPattern).test(k) ||
    (slash >= 0 && slash > settings.keyPrefixMaxLength)
  ) {
    return T.labelsDialog.schluesselFormat;
  }
  return isProtectedLabel(k, settings) ? T.labelsDialog.schluesselGeschuetzt : '';
}

/** German error of a label value, or '' when valid. */
export function labelValueError(value: string, settings: NodeLabelSettings): string {
  return new RegExp(settings.valuePattern).test(value.trim()) ? '' : T.labelsDialog.wertFormat;
}

/** The change SetNodeLabels needs to turn `original` into `rows`. */
export interface LabelChange {
  readonly set: Record<string, string>;
  readonly remove: string[];
}

/**
 * Diff between the editable labels before and the rows after editing.
 * Rows with an empty key are dropped; protected keys are never touched.
 */
export function labelChange(
  original: readonly LabelRow[],
  rows: readonly LabelRow[],
  settings: NodeLabelSettings,
): LabelChange {
  const before = new Map(original.map((r) => [r.key, r.value]));
  const after = new Map<string, string>();
  for (const row of rows) {
    const key = row.key.trim();
    if (key !== '' && !isProtectedLabel(key, settings)) {
      after.set(key, row.value.trim());
    }
  }
  const set: Record<string, string> = {};
  for (const [key, value] of after) {
    if (before.get(key) !== value) {
      set[key] = value;
    }
  }
  const remove = [...before.keys()].filter(
    (key) => !after.has(key) && !isProtectedLabel(key, settings),
  );
  return { set, remove: remove.sort() };
}

/** True if the change does nothing. */
export function isEmptyLabelChange(change: LabelChange): boolean {
  return Object.keys(change.set).length === 0 && change.remove.length === 0;
}

// --- Taints -----------------------------------------------------------------

/** One editable taint. */
export interface TaintRow {
  key: string;
  value: string;
  effect: string;
}

/** Taints split into the protected ones (kept) and the editable rows. */
export function splitTaints(taints: readonly K8sNodeTaintItem[]): {
  readonly protectedTaints: TaintRow[];
  readonly editable: TaintRow[];
} {
  const toRow = (t: K8sNodeTaintItem): TaintRow => ({
    key: t.key,
    value: t.value,
    effect: t.effect,
  });
  return {
    protectedTaints: taints.filter((t) => t.protected).map(toRow),
    editable: taints.filter((t) => !t.protected).map(toRow),
  };
}

/** German error of a taint key, or '' when valid. */
export function taintKeyError(key: string, settings: NodeLabelSettings): string {
  const k = key.trim();
  if (k === '') {
    return T.taintsDialog.schluesselFehlt;
  }
  const slash = k.indexOf('/');
  if (
    !new RegExp(settings.keyPattern).test(k) ||
    (slash >= 0 && slash > settings.keyPrefixMaxLength)
  ) {
    return T.taintsDialog.schluesselFormat;
  }
  return '';
}

/** German error of a taint value, or '' when valid. */
export function taintValueError(value: string, settings: NodeLabelSettings): string {
  return new RegExp(settings.valuePattern).test(value.trim()) ? '' : T.taintsDialog.wertFormat;
}

/** Error of the whole taint list (duplicates, count), or ''. */
export function taintListError(rows: readonly TaintRow[], settings: NodeTaintSettings): string {
  if (rows.length > settings.maxEntries) {
    return T.taintsDialog.zuViele(settings.maxEntries);
  }
  const seen = new Set<string>();
  for (const row of rows) {
    const id = `${row.key.trim()}:${row.effect}`;
    if (row.key.trim() !== '' && seen.has(id)) {
      return T.taintsDialog.doppelt(row.key.trim(), row.effect);
    }
    seen.add(id);
  }
  return '';
}

/** Error of the whole label list (duplicates, count), or ''. */
export function labelListError(rows: readonly LabelRow[], settings: NodeLabelSettings): string {
  const keys = rows.map((r) => r.key.trim()).filter((k) => k !== '');
  if (keys.length > settings.maxEntries) {
    return T.labelsDialog.zuViele(settings.maxEntries);
  }
  const seen = new Set<string>();
  for (const key of keys) {
    if (seen.has(key)) {
      return T.labelsDialog.doppelt(key);
    }
    seen.add(key);
  }
  return '';
}

/** Formats a taint as `key=value:Effect` (value omitted when empty). */
export function formatTaint(t: Pick<TaintRow, 'key' | 'value' | 'effect'>): string {
  return `${t.key}${t.value ? `=${t.value}` : ''}:${t.effect}`;
}
