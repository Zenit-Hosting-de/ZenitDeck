import { NBSP } from '../format';
import { formatMetric } from './units';

describe('formatMetric', () => {
  it.each([
    { unit: 'percent', value: 12.345, want: `12,3${NBSP}%` },
    { unit: 'bytes', value: 1536, want: `1,5${NBSP}KiB` },
    { unit: 'bytes_per_second', value: 2048, want: `2${NBSP}KiB/s` },
    { unit: 'bytes_per_second', value: -5, want: `0${NBSP}B/s` },
    { unit: 'seconds', value: 3700, want: `1${NBSP}h 1${NBSP}min` },
    { unit: 'load', value: 0.5, want: '0,50' },
    { unit: 'count', value: 1234.5, want: '1.234,5' },
    { unit: 'unknown', value: 7, want: '7' },
  ])('formats $value $unit as $want', ({ unit, value, want }) => {
    expect(formatMetric(unit, value, 'de-DE')).toBe(want);
  });
});
