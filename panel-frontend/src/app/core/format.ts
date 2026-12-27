import { timestampDate, type Timestamp } from '@bufbuild/protobuf/wkt';

/**
 * Formatting helpers. zenit-ui formats nothing itself; these produce the
 * German forms the design system asks for: comma as decimal mark, a
 * non-breaking space before units and dates as "18.09.2026, 15:55".
 */

/** Non-breaking space, placed before every unit. */
export const NBSP = ' ';

const MAX_INTL_CACHE = 64;

function getCached<T>(cache: Map<string, T>, key: string, create: () => T): T {
  const existing = cache.get(key);
  if (existing !== undefined) {
    return existing;
  }
  if (cache.size >= MAX_INTL_CACHE) {
    const oldest = cache.keys().next().value;
    if (oldest !== undefined) {
      cache.delete(oldest);
    }
  }
  const created = create();
  cache.set(key, created);
  return created;
}

const dateTimeFormats = new Map<string, Intl.DateTimeFormat>();
const relativeTimeFormats = new Map<string, Intl.RelativeTimeFormat>();
const numberFormats = new Map<string, Intl.NumberFormat>();

function getNumberFormat(
  locale: string,
  maxFractionDigits?: number,
  minFractionDigits?: number,
): Intl.NumberFormat {
  const key = `${locale}\0${minFractionDigits ?? ''}\0${maxFractionDigits ?? ''}`;
  return getCached(numberFormats, key, () => {
    const options: Intl.NumberFormatOptions = {};
    if (minFractionDigits !== undefined) {
      options.minimumFractionDigits = minFractionDigits;
    }
    if (maxFractionDigits !== undefined) {
      options.maximumFractionDigits = maxFractionDigits;
    }
    return new Intl.NumberFormat(locale, options);
  });
}

/** Converts an optional protobuf timestamp into a `Date`, or `undefined`. */
export function toDate(ts: Timestamp | undefined): Date | undefined {
  if (!ts || (ts.seconds === 0n && ts.nanos === 0)) {
    return undefined;
  }
  return timestampDate(ts);
}

/** Formats a date as "18.09.2026, 15:55". */
export function formatDateTime(date: Date, locale: string): string {
  const format = getCached(
    dateTimeFormats,
    `${locale}\0datetime`,
    () =>
      new Intl.DateTimeFormat(locale, {
        day: '2-digit',
        month: '2-digit',
        year: 'numeric',
        hour: '2-digit',
        minute: '2-digit',
      }),
  );
  return format.format(date);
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
  const format = getCached(
    relativeTimeFormats,
    `${locale}\0relative-auto`,
    () => new Intl.RelativeTimeFormat(locale, { numeric: 'auto' }),
  );
  for (const [unit, size] of RELATIVE_STEPS) {
    if (Math.abs(value) < size) {
      return format.format(Math.round(value), unit);
    }
    value /= size;
  }
  return format.format(Math.round(value), 'year');
}

/** Formats a number with configurable fraction digits using a cached formatter. */
export function formatDecimal(
  value: number,
  locale: string,
  maxFractionDigits: number,
  minFractionDigits = 0,
): string {
  return getNumberFormat(locale, maxFractionDigits, minFractionDigits).format(value);
}

/** Formats an integer (rounding fractional values) using a cached formatter. */
export function formatInteger(value: number, locale: string): string {
  return formatDecimal(value, locale, 0, 0);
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
  const number = formatDecimal(value, locale, digits, 0);
  return `${number}${NBSP}${BYTE_UNITS[unit]}`;
}

/** Formats a duration in milliseconds, for example "12 ms". */
export function formatMilliseconds(ms: number, locale: string): string {
  return `${getNumberFormat(locale).format(ms)}${NBSP}ms`;
}

/** Formats a percentage with at most one decimal, for example "12,5 %". */
export function formatPercent(value: number, locale: string): string {
  const number = formatDecimal(value, locale, 1, 0);
  return `${number}${NBSP}%`;
}

/** Formats a throughput, for example "1,2 MiB/s". */
export function formatRate(bytesPerSecond: number, locale: string): string {
  return `${formatBytes(Math.max(0, bytesPerSecond), locale)}/s`;
}

/** Formats a load average with two decimals, for example "0,52". */
export function formatLoad(value: number, locale: string): string {
  return formatDecimal(value, locale, 2, 2);
}

/** Formats a plain number, for example "1.234". */
export function formatNumber(value: number, locale: string): string {
  return formatDecimal(value, locale, 2, 0);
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
  const format = getCached(
    dateTimeFormats,
    `${locale}\0${withDate ? 'date-time-short' : 'time'}`,
    () =>
      new Intl.DateTimeFormat(locale, {
        ...(withDate ? { day: '2-digit', month: '2-digit' } : {}),
        hour: '2-digit',
        minute: '2-digit',
      }),
  );
  return format.format(date);
}
