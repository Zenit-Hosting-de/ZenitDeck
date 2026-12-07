import type { ZBadgeStatus } from 'zenit-ui';
import {
  K8sHealthState,
  K8sMetricField,
  type K8sClusterHealth,
  type K8sMetricSeries,
  type K8sProblem,
} from '../../../gen/zenitdeck/api/v1/k8smonitoring_pb';
import {
  formatBytes,
  formatDateTime,
  formatNumber,
  formatPercent,
  formatRelative,
  toDate,
} from '../../core/format';
import type { ChartRange, ChartSeries } from '../../placeholders/timeseries-chart/timeseries-chart';
import type { ExplorerLinkSettings, K8sMonitoringSettings } from './k8s-monitoring-settings';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sMonitoring;

/**
 * Pure view logic of the Kubernetes monitoring: health badge, summary
 * figures, problem rows with their links, and the chart series. Kept apart
 * from the components so it can be tested without a DOM.
 */

/** Badge colour and word; the word always accompanies the colour. */
export interface BadgeView {
  readonly badge: ZBadgeStatus;
  readonly text: string;
}

/** Badge of the overall health. */
export function healthStateView(state: K8sHealthState): BadgeView {
  switch (state) {
    case K8sHealthState.HEALTHY:
      return { badge: 'success', text: T.zustand.healthy };
    case K8sHealthState.WARNING:
      return { badge: 'warning', text: T.zustand.warning };
    case K8sHealthState.CRITICAL:
      return { badge: 'danger', text: T.zustand.critical };
    case K8sHealthState.UNREACHABLE:
      return { badge: 'danger', text: T.zustand.unreachable };
    default:
      return { badge: 'neutral', text: T.zustand.unknown };
  }
}

/** A figure of the summary row (`z-metric`). */
export interface SummaryMetric {
  readonly key: string;
  readonly label: string;
  readonly value: string;
  readonly sub: string;
  readonly percent: number | null;
}

function share(part: number, whole: number): number | null {
  return whole > 0 && Number.isFinite(part)
    ? Math.min(100, Math.max(0, (part / whole) * 100))
    : null;
}

/** The health summary as figures: nodes, pods, CPU, memory, PVCs, warning events. */
export function summaryMetrics(h: K8sClusterHealth, locale: string): SummaryMetric[] {
  const S = T.zusammenfassung;
  const metrics: SummaryMetric[] = [
    {
      key: 'nodes',
      label: S.nodes,
      value: S.nodesWert(h.nodesReady, h.nodesTotal),
      sub: S.nodesSub(Math.max(0, h.nodesTotal - h.nodesReady)),
      percent: null,
    },
    {
      key: 'pods',
      label: S.pods,
      value: S.podsWert(h.podsRunning, h.podsTotal),
      sub: S.podsSub(h.podsPending, h.podsFailing),
      percent: null,
    },
  ];
  if (h.metricsAvailable) {
    const cpu = share(h.cpuUsageCores, h.cpuAllocatableCores);
    const memUsed = Number(h.memoryUsageBytes);
    const memAlloc = Number(h.memoryAllocatableBytes);
    const mem = share(memUsed, memAlloc);
    metrics.push(
      {
        key: 'cpu',
        label: S.cpu,
        value: cpu === null ? T.unbekannt : formatPercent(cpu, locale),
        sub: S.nutzungSub(
          formatNumber(Math.round(h.cpuUsageCores * 100) / 100, locale),
          formatNumber(Math.round(h.cpuAllocatableCores * 100) / 100, locale),
        ),
        percent: cpu,
      },
      {
        key: 'memory',
        label: S.ram,
        value: mem === null ? T.unbekannt : formatPercent(mem, locale),
        sub: S.nutzungSub(formatBytes(memUsed, locale), formatBytes(memAlloc, locale)),
        percent: mem,
      },
    );
  }
  metrics.push(
    {
      key: 'pvcs',
      label: S.pvcs,
      value: formatNumber(h.pvcsPending, locale),
      sub: '',
      percent: null,
    },
    {
      key: 'events',
      label: S.warnungen,
      value: S.warnungenWert(formatNumber(Math.round(h.warningEventsPerMinute * 10) / 10, locale)),
      sub: '',
      percent: null,
    },
  );
  return metrics;
}

const SEVERITY_ORDER: Readonly<Record<string, number>> = { critical: 0, warning: 1, info: 2 };

/** Badge of a problem severity. */
export function severityView(severity: string): BadgeView {
  const text = T.schwere[severity] ?? severity;
  switch (severity) {
    case 'critical':
      return { badge: 'danger', text };
    case 'warning':
      return { badge: 'warning', text };
    default:
      return { badge: 'info', text };
  }
}

/** German name of a problem kind. */
export function kindText(kind: string): string {
  return T.arten[kind] ?? kind;
}

/** Kinds whose object is a node. */
const NODE_KINDS = new Set(['node_not_ready', 'node_pressure']);
/** Kinds whose object is a pod. */
const POD_KINDS = new Set(['pod_crashloop', 'pod_image_pull', 'pod_pending', 'pod_failed']);

/**
 * Replaces `{placeholder}` segments of a path template and returns router
 * commands (one per segment, so every value is URL-encoded by the router).
 * Returns undefined if a placeholder has no (non-empty) value.
 */
export function pathCommands(
  template: string,
  values: Readonly<Record<string, string>>,
): string[] | undefined {
  if (!template) {
    return undefined;
  }
  const segments: string[] = [];
  for (const part of template.split('/')) {
    if (part === '') {
      continue;
    }
    const m = /^\{(\w+)\}$/.exec(part);
    if (m) {
      const v = values[m[1]];
      if (!v) {
        return undefined;
      }
      segments.push(v);
    } else {
      segments.push(part);
    }
  }
  return ['/', ...segments];
}

/** Link of a problem into the node detail or the explorer, if available. */
export function problemLink(
  p: Pick<K8sProblem, 'kind' | 'namespace' | 'name' | 'node'>,
  clusterId: string,
  explorer: ExplorerLinkSettings,
): string[] | undefined {
  if (NODE_KINDS.has(p.kind)) {
    return pathCommands(explorer.nodePath, { cluster: clusterId, name: p.name });
  }
  if (!explorer.enabled) {
    return undefined;
  }
  if (POD_KINDS.has(p.kind)) {
    return pathCommands(explorer.podPath, {
      cluster: clusterId,
      namespace: p.namespace,
      name: p.name,
    });
  }
  if (p.kind === 'pvc_pending') {
    return pathCommands(explorer.pvcPath, {
      cluster: clusterId,
      namespace: p.namespace,
      name: p.name,
    });
  }
  return undefined;
}

/** One row of the problems table. */
export interface ProblemRow {
  readonly key: string;
  readonly kind: string;
  readonly kindText: string;
  readonly severity: BadgeView;
  readonly object: string;
  readonly namespace: string;
  /** Node of a pod problem. */
  readonly node: string;
  readonly reason: string;
  /** Untrusted text from the cluster; rendered as text only. */
  readonly message: string;
  readonly since: string;
  readonly sinceExact: string;
  /** Count (restarts, events); empty when not applicable. */
  readonly value: string;
  readonly link: string[] | undefined;
  readonly nodeLink: string[] | undefined;
}

/** Problems sorted by severity, then oldest first, cut to `maxProblems`. */
export function toProblemRows(
  problems: readonly K8sProblem[],
  clusterId: string,
  settings: Pick<K8sMonitoringSettings, 'explorer' | 'maxProblems'>,
  now: Date,
  locale: string,
): ProblemRow[] {
  const time = (p: K8sProblem) => toDate(p.since)?.getTime() ?? Number.MAX_SAFE_INTEGER;
  return [...problems]
    .sort(
      (a, b) =>
        (SEVERITY_ORDER[a.severity] ?? 3) - (SEVERITY_ORDER[b.severity] ?? 3) ||
        time(a) - time(b) ||
        a.name.localeCompare(b.name),
    )
    .slice(0, Math.max(0, settings.maxProblems))
    .map((p, i) => {
      const since = toDate(p.since);
      return {
        key: `${i}:${p.kind}:${p.namespace}/${p.name}`,
        kind: p.kind,
        kindText: kindText(p.kind),
        severity: severityView(p.severity),
        object: p.name,
        namespace: p.namespace,
        node: p.node,
        reason: p.reason,
        message: p.message,
        since: since ? formatRelative(since, now, locale) : T.unbekannt,
        sinceExact: since ? formatDateTime(since, locale) : '',
        value: p.value > 0 ? formatNumber(p.value, locale) : '',
        link: problemLink(p, clusterId, settings.explorer),
        nodeLink:
          p.node && POD_KINDS.has(p.kind)
            ? pathCommands(settings.explorer.nodePath, { cluster: clusterId, name: p.node })
            : undefined,
      };
    });
}

/** Options of the kind filter: "all" plus every kind with its count. */
export function kindOptions(rows: readonly ProblemRow[]): { value: string; label: string }[] {
  const counts = new Map<string, number>();
  for (const r of rows) {
    counts.set(r.kind, (counts.get(r.kind) ?? 0) + 1);
  }
  return [
    { value: '', label: `${T.probleme.alle} (${rows.length})` },
    ...[...counts.entries()]
      .sort((a, b) => kindText(a[0]).localeCompare(kindText(b[0])))
      .map(([kind, n]) => ({ value: kind, label: `${kindText(kind)} (${n})` })),
  ];
}

/** Time window of a range key ("1h", …) ending at `now`; unknown keys fall back to one hour. */
export function rangeOf(
  key: string,
  now: Date,
  rangeSeconds: Readonly<Record<string, number>>,
): ChartRange {
  const seconds = rangeSeconds[key] ?? 3600;
  return { from: new Date(now.getTime() - seconds * 1000), to: now };
}

/** One chart of the usage section. */
export interface ChartDef {
  readonly key: string;
  readonly title: string;
  readonly unit: string;
  readonly yMax: number | null;
  readonly fields: readonly K8sMetricField[];
}

/** The charts of the monitoring tab and the fields they need. */
export const CHARTS: readonly ChartDef[] = [
  {
    key: 'usage',
    title: T.verlauf.auslastung,
    unit: 'percent',
    yMax: 100,
    fields: [K8sMetricField.CPU_PERCENT, K8sMetricField.MEMORY_PERCENT],
  },
  {
    key: 'pods',
    title: T.verlauf.pods,
    unit: 'count',
    yMax: null,
    fields: [K8sMetricField.PODS_RUNNING, K8sMetricField.PODS_FAILING],
  },
  {
    key: 'nodes',
    title: T.verlauf.nodes,
    unit: 'count',
    yMax: null,
    fields: [K8sMetricField.NODES_READY],
  },
  {
    key: 'events',
    title: T.verlauf.events,
    unit: 'count',
    yMax: null,
    fields: [K8sMetricField.WARNING_EVENTS_PER_MINUTE],
  },
];

/** Proto field names of the series, as the panel reports them in `K8sMetricSeries.field`. */
const FIELD_NAMES: Readonly<Record<number, string>> = {
  [K8sMetricField.CPU_CORES]: 'cpu_cores',
  [K8sMetricField.MEMORY_BYTES]: 'memory_bytes',
  [K8sMetricField.CPU_PERCENT]: 'cpu_percent',
  [K8sMetricField.MEMORY_PERCENT]: 'memory_percent',
  [K8sMetricField.NODES_READY]: 'nodes_ready',
  [K8sMetricField.PODS_RUNNING]: 'pods_running',
  [K8sMetricField.PODS_FAILING]: 'pods_failing',
  [K8sMetricField.WARNING_EVENTS_PER_MINUTE]: 'warning_events_per_minute',
};

/** All fields the charts need, for one QueryClusterMetrics call. */
export function chartFields(): K8sMetricField[] {
  return [...new Set(CHARTS.flatMap((c) => c.fields))];
}

/** The series of one chart, in the order of its fields; missing ones stay empty. */
export function chartSeries(chart: ChartDef, series: readonly K8sMetricSeries[]): ChartSeries[] {
  return chart.fields.map((field) => {
    const name = FIELD_NAMES[field] ?? '';
    const match = series.find((s) => s.field === name && s.object === '');
    return {
      label: T.verlauf.reihe[name] ?? name,
      points: (match?.points ?? [])
        .map((p) => ({ time: toDate(p.time), value: p.value }))
        .filter((p): p is { time: Date; value: number } => !!p.time && Number.isFinite(p.value)),
    };
  });
}

/** One row of the certificates table. */
export interface CertificateRow {
  readonly key: string;
  readonly source: string;
  readonly subject: string;
  readonly notAfter: string;
  readonly daysLeft: BadgeView;
  readonly isCa: boolean;
}

/** Certificates, soonest expiry first; badge danger below 7 days, warning below 30. */
export function toCertificateRows(h: K8sClusterHealth, locale: string): CertificateRow[] {
  return [...h.certificates]
    .sort((a, b) => a.daysLeft - b.daysLeft)
    .map((c, i) => {
      const notAfter = toDate(c.notAfter);
      const badge: ZBadgeStatus =
        c.daysLeft < 7 ? 'danger' : c.daysLeft < 30 ? 'warning' : 'success';
      return {
        key: `${i}:${c.source}`,
        source: c.source,
        subject: c.subject,
        notAfter: notAfter ? formatDateTime(notAfter, locale) : T.unbekannt,
        daysLeft: { badge, text: T.zertifikate.tageWert(c.daysLeft) },
        isCa: c.isCa,
      };
    });
}
