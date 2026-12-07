import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { create } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import {
  formatBytes,
  formatDateTime,
  formatDuration,
  formatLoad,
  formatMilliseconds,
  formatNumber,
  formatPercent,
  formatRate,
  formatRelative,
  formatTime,
  NBSP,
  toDate,
} from './format';

const LOCALE = 'de-DE';

describe('format', () => {
  describe('formatBytes', () => {
    it.each([
      { bytes: 0, want: `0${NBSP}B` },
      { bytes: 1023, want: `1.023${NBSP}B` },
      { bytes: 1024, want: `1${NBSP}KiB` },
      { bytes: 1536, want: `1,5${NBSP}KiB` },
      { bytes: 16_000_000_000n, want: `14,9${NBSP}GiB` },
      { bytes: 1024 ** 5 * 3, want: `3${NBSP}PiB` },
    ])('formats $bytes as $want', ({ bytes, want }) => {
      expect(formatBytes(bytes, LOCALE)).toBe(want);
    });
  });

  describe('formatRelative', () => {
    const now = new Date('2026-12-07T12:00:00Z');
    it.each([
      { offsetSeconds: 0, want: 'jetzt' },
      { offsetSeconds: -30, want: 'vor 30 Sekunden' },
      { offsetSeconds: -300, want: 'vor 5 Minuten' },
      { offsetSeconds: 3600, want: 'in 1 Stunde' },
      { offsetSeconds: -2 * 86400, want: 'vorgestern' },
      { offsetSeconds: -400 * 86400, want: 'letztes Jahr' },
    ])('formats an offset of $offsetSeconds s as "$want"', ({ offsetSeconds, want }) => {
      const date = new Date(now.getTime() + offsetSeconds * 1000);
      expect(formatRelative(date, now, LOCALE)).toBe(want);
    });
  });

  it('formats date and time the German way', () => {
    const date = new Date(2026, 8, 18, 15, 55);
    expect(formatDateTime(date, LOCALE)).toBe('18.09.2026, 15:55');
  });

  it('formats milliseconds with a non-breaking space', () => {
    expect(formatMilliseconds(1234, LOCALE)).toBe(`1.234${NBSP}ms`);
  });

  describe('toDate', () => {
    it.each([
      { name: 'undefined', ts: undefined, want: undefined },
      { name: 'zero timestamp', ts: create(TimestampSchema), want: undefined },
      {
        name: 'real timestamp',
        ts: timestampFromDate(new Date('2026-01-02T03:04:05Z')),
        want: new Date('2026-01-02T03:04:05Z'),
      },
    ])('converts $name', ({ ts, want }) => {
      expect(toDate(ts)).toEqual(want);
    });
  });
});

describe('metric formats', () => {
  it.each([
    { fn: () => formatPercent(42.56, LOCALE), want: `42,6${NBSP}%` },
    { fn: () => formatPercent(100, LOCALE), want: `100${NBSP}%` },
    { fn: () => formatRate(1536, LOCALE), want: `1,5${NBSP}KiB/s` },
    { fn: () => formatLoad(1, LOCALE), want: '1,00' },
    { fn: () => formatNumber(1234.567, LOCALE), want: '1.234,57' },
    { fn: () => formatDuration(42), want: `42${NBSP}s` },
    { fn: () => formatDuration(-1), want: `0${NBSP}s` },
    { fn: () => formatDuration(300), want: `5${NBSP}min` },
    { fn: () => formatDuration(3 * 3600 + 120), want: `3${NBSP}h 2${NBSP}min` },
    { fn: () => formatDuration(2 * 86400 + 21 * 3600), want: `2${NBSP}d 21${NBSP}h` },
  ])('formats to $want', ({ fn, want }) => {
    expect(fn()).toBe(want);
  });

  it('formats times with and without date', () => {
    const date = new Date('2026-12-07T15:55:00');
    expect(formatTime(date, LOCALE, false)).toBe('15:55');
    expect(formatTime(date, LOCALE, true)).toBe('07.12., 15:55');
  });
});
