import { MetricField, type Series } from '../../../gen/zenitdeck/api/v1/metrics_pb';
import { toDate } from '../../core/format';
import { TEXTE } from '../../i18n/texte';
import type { ChartPoint, ChartSeries } from '../../placeholders/timeseries-chart/chart-geometry';

/** Fields the detail page requests for its history charts. */
export const HISTORY_FIELDS: readonly MetricField[] = [
  MetricField.CPU,
  MetricField.MEM_USED,
  MetricField.MEM_TOTAL,
  MetricField.SWAP_USED,
  MetricField.NET_RX,
  MetricField.NET_TX,
  MetricField.DISK_READ,
  MetricField.DISK_WRITE,
  MetricField.LOAD1,
  MetricField.LOAD5,
  MetricField.LOAD15,
];

/** One chart of the history panel. */
export interface ChartModel {
  readonly key: string;
  readonly title: string;
  /** Unit as the panel names it, passed on to the chart for formatting. */
  readonly unit: string;
  /** Fixed upper bound of the y axis; `null` derives it from the data. */
  readonly yMax: number | null;
  readonly series: readonly ChartSeries[];
}

/** Prefix and suffix of the per-mountpoint disk series, e.g. "disk_used_percent{mountpoint=/var}". */
const DISK_PREFIX = 'disk_used_percent{mountpoint=';
const DISK_SUFFIX = '}';

/** Mountpoint of a disk series name, or `undefined` for other series. */
export function diskMountpoint(name: string): string | undefined {
  return name.startsWith(DISK_PREFIX) && name.endsWith(DISK_SUFFIX)
    ? name.slice(DISK_PREFIX.length, -DISK_SUFFIX.length)
    : undefined;
}

function points(series: Series | undefined): ChartPoint[] {
  if (!series) {
    return [];
  }
  const out: ChartPoint[] = [];
  for (const p of series.points) {
    const time = toDate(p.time);
    if (time) {
      out.push({ time, value: p.value });
    }
  }
  return out;
}

/**
 * Groups the series of a `QueryRange` answer into the charts of the detail
 * page: CPU, memory, disk usage per mountpoint, network, disk I/O and load.
 * Series that are missing in the answer appear without points.
 */
export function buildHistoryCharts(series: readonly Series[]): ChartModel[] {
  const byName = new Map(series.map((s) => [s.name, s]));
  const R = TEXTE.detail.reihe;
  const D = TEXTE.detail.diagramm;
  const named = (name: string, label: string): ChartSeries => ({ label, points: points(byName.get(name)) });
  const disks = series
    .map((s) => ({ mount: diskMountpoint(s.name), s }))
    .filter((d): d is { mount: string; s: Series } => d.mount !== undefined)
    .sort((a, b) => a.mount.localeCompare(b.mount))
    .map((d) => ({ label: d.mount, points: points(d.s) }));
  return [
    { key: 'cpu', title: D.cpu, unit: 'percent', yMax: 100, series: [named('cpu', R.cpu)] },
    {
      key: 'ram',
      title: D.ram,
      unit: 'bytes',
      yMax: null,
      series: [named('mem_used', R.memUsed), named('mem_total', R.memTotal), named('swap_used', R.swapUsed)],
    },
    { key: 'disk', title: D.disk, unit: 'percent', yMax: 100, series: disks },
    {
      key: 'net',
      title: D.netz,
      unit: 'bytes_per_second',
      yMax: null,
      series: [named('net_rx', R.netRx), named('net_tx', R.netTx)],
    },
    {
      key: 'io',
      title: D.io,
      unit: 'bytes_per_second',
      yMax: null,
      series: [named('disk_read', R.diskRead), named('disk_write', R.diskWrite)],
    },
    {
      key: 'load',
      title: D.last,
      unit: 'load',
      yMax: null,
      series: [named('load1', R.load1), named('load5', R.load5), named('load15', R.load15)],
    },
  ];
}
