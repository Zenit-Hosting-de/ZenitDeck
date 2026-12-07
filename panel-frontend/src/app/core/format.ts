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
