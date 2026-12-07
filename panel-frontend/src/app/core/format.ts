import { timestampDate, type Timestamp } from '@bufbuild/protobuf/wkt';

/**
 * Formatting helpers. zenit-ui formats nothing itself; these produce the
 * German forms the design system asks for: comma as decimal mark, a
 * non-breaking space before units and dates as "18.09.2026, 15:55".
 */

/** Non-breaking space, placed before every unit. */
export const NBSP = ' ';

/** Converts an optional protobuf timestamp into a `Date`, or `undefined`. */
export function toDate(ts: Timestamp | undefined): Date | undefined {
  if (!ts || (ts.seconds === 0n && ts.nanos === 0)) {
    return undefined;
  }
  return timestampDate(ts);
}

/** Formats a date as "18.09.2026, 15:55". */
export function formatDateTime(date: Date, locale: string): string {
  return new Intl.DateTimeFormat(locale, {
    day: '2-digit',
    month: '2-digit',
    year: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
  }).format(date);
}

const RELATIVE_STEPS: readonly [Intl.RelativeTimeFormatUnit, number][] = [
  ['second', 60],
  ['minute', 60],
  ['hour', 24],
  ['day', 30],
  ['month', 12],
  ['year', Number.POSITIVE_INFINITY],
];

/**
 * Formats the distance between `date` and `now` as relative time, for example
 * "vor 5 Minuten" or "in 1 Stunde".
 */
export function formatRelative(date: Date, now: Date, locale: string): string {
  let value = (date.getTime() - now.getTime()) / 1000;
  const format = new Intl.RelativeTimeFormat(locale, { numeric: 'auto' });
  for (const [unit, size] of RELATIVE_STEPS) {
    if (Math.abs(value) < size) {
      return format.format(Math.round(value), unit);
    }
    value /= size;
  }
  return format.format(Math.round(value), 'year');
}

const BYTE_UNITS = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'] as const;

/** Formats a byte count with binary units, for example "15,6 GiB". */
export function formatBytes(bytes: bigint | number, locale: string): string {
  let value = Number(bytes);
  let unit = 0;
  while (value >= 1024 && unit < BYTE_UNITS.length - 1) {
    value /= 1024;
    unit++;
  }
  const digits = unit === 0 ? 0 : 1;
  const number = new Intl.NumberFormat(locale, {
    maximumFractionDigits: digits,
    minimumFractionDigits: 0,
  }).format(value);
  return `${number}${NBSP}${BYTE_UNITS[unit]}`;
}

/** Formats a duration in milliseconds, for example "12 ms". */
export function formatMilliseconds(ms: number, locale: string): string {
  return `${new Intl.NumberFormat(locale).format(ms)}${NBSP}ms`;
}

/** Formats a percentage with at most one decimal, for example "12,5 %". */
export function formatPercent(value: number, locale: string): string {
  const number = new Intl.NumberFormat(locale, { maximumFractionDigits: 1 }).format(value);
  return `${number}${NBSP}%`;
}

/** Formats a throughput, for example "1,2 MiB/s". */
export function formatRate(bytesPerSecond: number, locale: string): string {
  return `${formatBytes(Math.max(0, bytesPerSecond), locale)}/s`;
}

/** Formats a load average with two decimals, for example "0,52". */
export function formatLoad(value: number, locale: string): string {
  return new Intl.NumberFormat(locale, { minimumFractionDigits: 2, maximumFractionDigits: 2 }).format(
    value,
  );
}

/** Formats a plain number, for example "1.234". */
export function formatNumber(value: number, locale: string): string {
  return new Intl.NumberFormat(locale, { maximumFractionDigits: 2 }).format(value);
}

/**
 * Formats a duration in seconds with its two largest units, for example
 * "3 d 4 h", "5 h 12 min" or "42 s".
 */
export function formatDuration(totalSeconds: number): string {
  const seconds = Math.max(0, Math.floor(totalSeconds));
  const days = Math.floor(seconds / 86400);
  const hours = Math.floor((seconds % 86400) / 3600);
  const minutes = Math.floor((seconds % 3600) / 60);
  const unit = (value: number, name: string) => `${value}${NBSP}${name}`;
  if (days > 0) {
    return `${unit(days, 'd')} ${unit(hours, 'h')}`;
  }
  if (hours > 0) {
    return `${unit(hours, 'h')} ${unit(minutes, 'min')}`;
  }
  if (minutes > 0) {
    return unit(minutes, 'min');
  }
  return unit(seconds, 's');
}

/** Formats a time of day, with the date when `withDate` is set: "15:55" or "07.12., 15:55". */
export function formatTime(date: Date, locale: string, withDate: boolean): string {
  return new Intl.DateTimeFormat(locale, {
    ...(withDate ? { day: '2-digit', month: '2-digit' } : {}),
    hour: '2-digit',
    minute: '2-digit',
  }).format(date);
}
