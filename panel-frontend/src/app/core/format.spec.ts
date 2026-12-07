import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { create } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import { formatBytes, formatDateTime, formatMilliseconds, formatRelative, NBSP, toDate } from './format';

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
