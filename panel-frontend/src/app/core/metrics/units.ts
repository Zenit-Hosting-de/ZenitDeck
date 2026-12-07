import { formatBytes, formatDuration, formatLoad, formatNumber, formatPercent, formatRate } from '../format';

/** Units of metric series, as the panel names them in `Series.unit`. */
export type MetricUnit = 'percent' | 'bytes' | 'bytes_per_second' | 'seconds' | 'load' | 'count';

/** Formats `value` in `unit` for display. Unknown units print the plain number. */
export function formatMetric(unit: string, value: number, locale: string): string {
  switch (unit) {
    case 'percent':
      return formatPercent(value, locale);
    case 'bytes':
      return formatBytes(Math.max(0, Math.round(value)), locale);
    case 'bytes_per_second':
      return formatRate(value, locale);
    case 'seconds':
      return formatDuration(value);
    case 'load':
      return formatLoad(value, locale);
    default:
      return formatNumber(value, locale);
  }
}
