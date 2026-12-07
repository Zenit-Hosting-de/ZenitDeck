import type { ZSort } from 'zenit-ui';
import type { MetricSample } from '../../../gen/zenitdeck/agent/v1/metrics_pb';
import type { Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import {
  formatBytes,
  formatDateTime,
  formatDuration,
  formatLoad,
  formatPercent,
  formatRate,
  formatRelative,
  toDate,
} from '../../core/format';
import { toSampleView } from '../../core/metrics/sample-view';
import { statusView, type StatusView } from '../../core/server-status';
import { TEXTE } from '../../i18n/texte';
import type { AgentHealthSettings } from '../../core/settings/app-settings';
import { formatLabel, labelsToRows } from '../../shared/label-editor/labels';
import { certBadge, type CertBadge } from './agent-health';

/** Labels shown per row before the rest collapses into "+N". */
export const VISIBLE_LABELS = 3;

/** A usage figure of a row: the number for sorting and the bar, the text for display. */
export interface UsageCell {
  readonly percent: number | null;
  readonly text: string;
  readonly sub: string;
}

/** Live metric values of a row, already formatted. */
export interface MetricCells {
  /** True when the sample is older than the configured limit; the cells are shown muted. */
  readonly stale: boolean;
  /** "Veraltet, Stand …" for outdated samples, empty otherwise. */
  readonly staleText: string;
  readonly cpu: UsageCell;
  readonly ram: UsageCell;
  readonly disk: UsageCell;
  readonly netRx: number;
  readonly netTx: number;
  readonly netRxText: string;
  readonly netTxText: string;
  readonly load1: number;
  readonly loadText: string;
  readonly uptimeSeconds: number;
  readonly uptimeText: string;
}

/** One row of the server table, already formatted for display. */
export interface ServerRow {
  readonly id: string;
  readonly name: string;
  readonly status: StatusView;
  readonly labels: readonly string[];
  readonly hiddenLabels: readonly string[];
  readonly os: string;
  readonly agentVersion: string;
  readonly lastSeen: Date | undefined;
  readonly lastSeenText: string;
  readonly lastSeenTitle: string;
  /** `undefined` while the agent has not sent any sample. */
  readonly metrics: MetricCells | undefined;
  /** Warning when the agent certificate renewal is overdue or the certificate expired. */
  readonly certWarning: CertBadge | undefined;
}

/** Context for formatting rows. */
export interface RowContext {
  /** Anchors relative times and the staleness check. */
  readonly now: Date;
  readonly locale: string;
  /** Latest sample per server id. */
  readonly samples: ReadonlyMap<string, MetricSample>;
  readonly staleAfterMs: number;
  /** Grace period of the certificate check. */
  readonly agentHealth: AgentHealthSettings;
}

/** Formats the live values of one sample. */
export function toMetricCells(sample: MetricSample, ctx: RowContext): MetricCells {
  const v = toSampleView(sample, ctx.now, ctx.staleAfterMs);
  const { locale } = ctx;
  const usage = (percent: number | null, sub: string): UsageCell => ({
    percent,
    text: percent === null ? TEXTE.server.unbekannt : formatPercent(percent, locale),
    sub,
  });
  return {
    stale: v.stale,
    staleText: v.stale && v.time ? TEXTE.server.veraltet(formatDateTime(v.time, locale)) : '',
    cpu: usage(v.cpuPercent, ''),
    ram: usage(
      v.memPercent,
      v.memPercent === null
        ? ''
        : TEXTE.server.belegt(formatBytes(v.memUsedBytes, locale), formatBytes(v.memTotalBytes, locale)),
    ),
    disk: usage(v.disk?.percent ?? null, v.disk?.mountpoint ?? ''),
    netRx: v.netRx,
    netTx: v.netTx,
    netRxText: formatRate(v.netRx, locale),
    netTxText: formatRate(v.netTx, locale),
    load1: v.load1,
    loadText: TEXTE.server.last(
      formatLoad(v.load1, locale),
      formatLoad(v.load5, locale),
      formatLoad(v.load15, locale),
    ),
    uptimeSeconds: v.uptimeSeconds,
    uptimeText: formatDuration(v.uptimeSeconds),
  };
}

/** Turns API servers and their latest samples into table rows. */
export function toServerRows(servers: readonly Server[], ctx: RowContext): ServerRow[] {
  const { now, locale } = ctx;
  return servers.map((server) => {
    const labels = labelsToRows(server.labels).map((row) => formatLabel(row.key, row.value));
    const inventory = server.inventory;
    const lastSeen = toDate(server.lastSeenAt);
    const os = [inventory?.osName, inventory?.osVersion].filter(Boolean).join(' ');
    const sample = ctx.samples.get(server.id);
    return {
      id: server.id,
      name: server.name,
      status: statusView(server.status),
      labels: labels.slice(0, VISIBLE_LABELS),
      hiddenLabels: labels.slice(VISIBLE_LABELS),
      os: os || TEXTE.server.unbekannt,
      agentVersion: server.agentVersion || TEXTE.server.unbekannt,
      lastSeen,
      lastSeenText: lastSeen ? formatRelative(lastSeen, now, locale) : TEXTE.server.nie,
      lastSeenTitle: lastSeen ? formatDateTime(lastSeen, locale) : '',
      metrics: sample ? toMetricCells(sample, ctx) : undefined,
      certWarning: certBadge(server, now, ctx.agentHealth),
    };
  });
}

/** Order of the status column: online first. */
const STATUS_RANK: Record<StatusView['badge'], number> = {
  success: 0,
  warning: 1,
  danger: 2,
  info: 3,
  neutral: 4,
};

/** Sort value of the metric columns; `undefined` when the row has no value. */
const METRIC_KEYS: Record<string, (m: MetricCells) => number | null> = {
  cpu: (m) => m.cpu.percent,
  ram: (m) => m.ram.percent,
  disk: (m) => m.disk.percent,
  net: (m) => m.netRx + m.netTx,
  load: (m) => m.load1,
  uptime: (m) => m.uptimeSeconds,
};

/**
 * Sorts rows as the table header asked; `null` keeps the API order. Rows
 * without a metric value stay at the end in both directions.
 */
export function sortServerRows(rows: readonly ServerRow[], sort: ZSort | null): ServerRow[] {
  const sorted = [...rows];
  if (!sort) {
    return sorted;
  }
  const dir = sort.direction === 'asc' ? 1 : -1;
  const byName = (a: ServerRow, b: ServerRow) => a.name.localeCompare(b.name, 'de');
  const metric = METRIC_KEYS[sort.key];
  return sorted.sort((a, b) => {
    let result: number;
    if (metric) {
      const va = a.metrics ? metric(a.metrics) : null;
      const vb = b.metrics ? metric(b.metrics) : null;
      if (va === null || vb === null) {
        return va === vb ? byName(a, b) : va === null ? 1 : -1;
      }
      result = va - vb;
      return dir * result || byName(a, b);
    }
    switch (sort.key) {
      case 'status':
        result = STATUS_RANK[a.status.badge] - STATUS_RANK[b.status.badge];
        break;
      case 'lastSeen':
        result = (a.lastSeen?.getTime() ?? 0) - (b.lastSeen?.getTime() ?? 0);
        break;
      case 'os':
      case 'agentVersion':
        result = a[sort.key].localeCompare(b[sort.key], 'de', { numeric: true });
        break;
      default:
        result = byName(a, b);
    }
    return dir * (result || byName(a, b));
  });
}
