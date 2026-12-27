import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { create } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import {
  formatBytes,
  formatDateTime,
  formatDecimal,
  formatDuration,
  formatInteger,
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
  afterEach(() => {
    vi.restoreAllMocks();
  });

  describe('formatBytes', () => {
    it.each([
      { bytes: 0, want: `0${NBSP}B` },
      { bytes: -10, want: `-10${NBSP}B` },
      { bytes: Number.NaN, want: `NaN${NBSP}B` },
      { bytes: 1023, want: `1.023${NBSP}B` },
      { bytes: 1024, want: `1${NBSP}KiB` },
      { bytes: 1536, want: `1,5${NBSP}KiB` },
      { bytes: 16_000_000_000n, want: `14,9${NBSP}GiB` },
      { bytes: 1024 ** 5 * 3, want: `3${NBSP}PiB` },
      { bytes: 1024 ** 6, want: `1.024${NBSP}PiB` },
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
    expect(formatMilliseconds(0, LOCALE)).toBe(`0${NBSP}ms`);
    expect(formatMilliseconds(-5.25, LOCALE)).toBe(`-5,25${NBSP}ms`);
    expect(formatMilliseconds(12.3456, LOCALE)).toBe(`12,346${NBSP}ms`);
    expect(formatMilliseconds(Number.NaN, LOCALE)).toBe(`NaN${NBSP}ms`);
  });

  describe('formatDecimal and formatInteger', () => {
    it.each([
      { value: 0, max: 2, min: 0, locale: 'de-DE', want: '0' },
      { value: 1234.5, max: 2, min: 2, locale: 'de-DE', want: '1.234,50' },
      { value: 1234.567, max: 2, min: 0, locale: 'en-US', want: '1,234.57' },
      { value: -9876.5, max: 1, min: 1, locale: 'de-DE', want: '-9.876,5' },
      { value: Number.NaN, max: 2, min: 0, locale: 'de-DE', want: 'NaN' },
      { value: 1_234_567_890.123, max: 3, min: 0, locale: 'en-US', want: '1,234,567,890.123' },
    ])('formats decimal $value ($locale, $min..$max) as $want', ({ value, max, min, locale, want }) => {
      expect(formatDecimal(value, locale, max, min)).toBe(want);
    });

    it('uses default minFractionDigits of 0 for formatDecimal', () => {
      expect(formatDecimal(42, 'de-DE', 2)).toBe('42');
      expect(formatDecimal(42.345, 'de-DE', 2)).toBe('42,35');
    });

    it.each([
      { value: 0, locale: 'de-DE', want: '0' },
      { value: -42.6, locale: 'de-DE', want: '-43' },
      { value: 1234567.4, locale: 'de-DE', want: '1.234.567' },
      { value: 1234567.4, locale: 'en-US', want: '1,234,567' },
      { value: Number.NaN, locale: 'de-DE', want: 'NaN' },
    ])('formats integer $value ($locale) as $want', ({ value, locale, want }) => {
      expect(formatInteger(value, locale)).toBe(want);
    });
  });

  describe('locale switching and edge cases', () => {
    it('switches formatting cleanly across locales', () => {
      const now = new Date('2026-12-07T12:00:00Z');
      const earlier = new Date('2026-12-07T11:55:00Z');
      expect(formatPercent(12.5, 'de-DE')).toBe(`12,5${NBSP}%`);
      expect(formatPercent(12.5, 'en-US')).toBe(`12.5${NBSP}%`);
      expect(formatLoad(0.5, 'de-DE')).toBe('0,50');
      expect(formatLoad(0.5, 'en-US')).toBe('0.50');
      expect(formatNumber(1234.567, 'en-US')).toBe('1,234.57');
      expect(formatRelative(earlier, now, 'en-US')).toBe('5 minutes ago');
      expect(formatRelative(earlier, now, 'de-DE')).toBe('vor 5 Minuten');
    });

    it('handles negative, zero, NaN and large numbers', () => {
      expect(formatPercent(0, LOCALE)).toBe(`0${NBSP}%`);
      expect(formatPercent(-3.46, LOCALE)).toBe(`-3,5${NBSP}%`);
      expect(formatPercent(Number.NaN, LOCALE)).toBe(`NaN${NBSP}%`);
      expect(formatLoad(-0.125, LOCALE)).toBe('-0,13');
      expect(formatLoad(Number.NaN, LOCALE)).toBe('NaN');
      expect(formatNumber(0, LOCALE)).toBe('0');
      expect(formatNumber(-1_000_000.5, LOCALE)).toBe('-1.000.000,5');
      expect(formatNumber(Number.NaN, LOCALE)).toBe('NaN');
    });
  });

  describe('Intl formatter caching', () => {
    it('reuses cached formatters for repeated calls and evicts oldest entries past capacity', () => {
      const RealNumberFormat = Intl.NumberFormat;
      const RealDateTimeFormat = Intl.DateTimeFormat;
      const RealRelativeTimeFormat = Intl.RelativeTimeFormat;
      let nfCalls = 0;
      let dtfCalls = 0;
      let rtfCalls = 0;

      vi.spyOn(Intl, 'NumberFormat').mockImplementation(function (
        this: Intl.NumberFormat,
        locales?: Intl.LocalesArgument,
        options?: Intl.NumberFormatOptions,
      ) {
        nfCalls++;
        return new RealNumberFormat(locales, options);
      } as unknown as typeof Intl.NumberFormat);
      vi.spyOn(Intl, 'DateTimeFormat').mockImplementation(function (
        this: Intl.DateTimeFormat,
        locales?: Intl.LocalesArgument,
        options?: Intl.DateTimeFormatOptions,
      ) {
        dtfCalls++;
        return new RealDateTimeFormat(locales, options);
      } as unknown as typeof Intl.DateTimeFormat);
      vi.spyOn(Intl, 'RelativeTimeFormat').mockImplementation(function (
        this: Intl.RelativeTimeFormat,
        locales?: Intl.LocalesArgument,
        options?: Intl.RelativeTimeFormatOptions,
      ) {
        rtfCalls++;
        return new RealRelativeTimeFormat(locales, options);
      } as unknown as typeof Intl.RelativeTimeFormat);

      const date = new Date(2026, 8, 18, 15, 55);
      const now = new Date('2026-12-07T12:00:00Z');

      // NumberFormat reuse across shared option combinations.
      const nfLocale = 'en-x-nf0';
      formatInteger(10, nfLocale);
      const afterFirstInt = nfCalls;
      formatInteger(20, nfLocale);
      formatBytes(512, nfLocale);
      expect(nfCalls).toBe(afterFirstInt);

      formatDecimal(1.23, nfLocale, 2, 2);
      const afterFirstLoad = nfCalls;
      formatLoad(0.75, nfLocale);
      expect(nfCalls).toBe(afterFirstLoad);

      // DateTimeFormat reuse.
      const dtfLocale = 'en-x-dt0';
      formatDateTime(date, dtfLocale);
      const afterFirstDtf = dtfCalls;
      formatDateTime(now, dtfLocale);
      expect(dtfCalls).toBe(afterFirstDtf);

      // RelativeTimeFormat reuse.
      const rtfLocale = 'en-x-rt0';
      formatRelative(date, now, rtfLocale);
      const afterFirstRtf = rtfCalls;
      formatRelative(now, now, rtfLocale);
      expect(rtfCalls).toBe(afterFirstRtf);

      // Exceed MAX_INTL_CACHE (64) and verify oldest key gets evicted while newest stays cached.
      for (let i = 1; i <= 65; i++) {
        expect(formatDecimal(1, `en-x-c${i}`, 0)).toBe('1');
        expect(formatDateTime(date, `en-x-d${i}`)).toBeTruthy();
        expect(formatRelative(now, now, `en-x-r${i}`)).toBeTruthy();
      }
      const beforeRecheckNf = nfCalls;
      const beforeRecheckDtf = dtfCalls;
      const beforeRecheckRtf = rtfCalls;

      // Most recent entry should still be cached.
      formatDecimal(1, 'en-x-c65', 0);
      formatDateTime(date, 'en-x-d65');
      formatRelative(now, now, 'en-x-r65');
      expect(nfCalls).toBe(beforeRecheckNf);
      expect(dtfCalls).toBe(beforeRecheckDtf);
      expect(rtfCalls).toBe(beforeRecheckRtf);

      // Oldest entries should have been evicted and re-created.
      formatInteger(1, nfLocale);
      formatDateTime(date, dtfLocale);
      formatRelative(now, now, rtfLocale);
      expect(nfCalls).toBe(beforeRecheckNf + 1);
      expect(dtfCalls).toBe(beforeRecheckDtf + 1);
      expect(rtfCalls).toBe(beforeRecheckRtf + 1);
    });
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
