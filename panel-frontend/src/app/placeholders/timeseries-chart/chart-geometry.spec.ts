import { medianStep, niceCeil, niceCeilBinary, seriesPath, seriesStats, timeTicks, type ChartPoint } from './chart-geometry';

const T0 = new Date('2026-12-07T12:00:00Z').getTime();
const pt = (minutes: number, value: number): ChartPoint => ({ time: new Date(T0 + minutes * 60_000), value });
const RANGE = { from: new Date(T0), to: new Date(T0 + 10 * 60_000) };
const BOX = { left: 0, top: 0, width: 100, height: 100 };

describe('chart geometry', () => {
  it.each([
    { max: 0, want: 1 },
    { max: -3, want: 1 },
    { max: Number.NaN, want: 1 },
    { max: 0.7, want: 1 },
    { max: 1, want: 1 },
    { max: 1.2, want: 2 },
    { max: 2.2, want: 2.5 },
    { max: 42, want: 50 },
    { max: 730, want: 1000 },
    { max: 3_000_000, want: 5_000_000 },
  ])('niceCeil($max) = $want', ({ max, want }) => {
    expect(niceCeil(max)).toBe(want);
  });

  it.each([
    { max: 0, want: 1 },
    { max: 700, want: 1000 },
    { max: 8 * 1024 ** 3, want: 10 * 1024 ** 3 },
    { max: 3 * 1024 ** 2, want: 5 * 1024 ** 2 },
    { max: 1500, want: 2 * 1024 },
  ])('niceCeilBinary($max) = $want', ({ max, want }) => {
    expect(niceCeilBinary(max)).toBe(want);
  });

  it.each([
    { points: [], want: 0 },
    { points: [pt(0, 1)], want: 0 },
    { points: [pt(0, 1), pt(1, 1), pt(2, 1), pt(10, 1)], want: 60_000 },
  ])('medianStep of $points.length points', ({ points, want }) => {
    expect(medianStep(points)).toBe(want);
  });

  it.each([
    { name: 'empty', points: [], want: '' },
    { name: 'single point as dot', points: [pt(5, 50)], want: 'M50,50 L50,50' },
    { name: 'line', points: [pt(0, 0), pt(5, 50), pt(10, 100)], want: 'M0,100 L50,50 L100,0' },
    {
      name: 'gap splits the line',
      points: [pt(0, 0), pt(1, 0), pt(2, 0), pt(8, 50), pt(9, 50)],
      want: 'M0,100 L10,100 L20,100 M80,50 L90,50',
    },
    { name: 'clamps to the axis', points: [pt(0, -5), pt(10, 500)], want: 'M0,100 L100,0' },
    { name: 'drops points outside the range', points: [pt(-1, 10), pt(0, 0), pt(11, 10)], want: 'M0,100 L0,100' },
  ])('seriesPath: $name', ({ points, want }) => {
    expect(seriesPath(points, RANGE, 100, BOX)).toBe(want);
  });

  it('spreads time ticks over the range', () => {
    expect(timeTicks(RANGE, 3).map((d) => d.getTime())).toEqual([T0, T0 + 5 * 60_000, T0 + 10 * 60_000]);
    expect(timeTicks(RANGE, 1)).toHaveLength(2);
  });

  it('computes stats', () => {
    expect(seriesStats([])).toBeUndefined();
    expect(seriesStats([pt(0, 1), pt(1, 5), pt(2, 3)])).toEqual({ last: 3, mean: 3, max: 5 });
  });

  it('handles large series without stack overflow', () => {
    const points: ChartPoint[] = Array.from({ length: 200_000 }, (_, i) => ({
      time: new Date(T0 + (i / 200_000) * 600_000),
      value: i % 100,
    }));
    expect(seriesStats(points)).toEqual({ last: 99, mean: 49.5, max: 99 });
    expect(seriesPath(points, RANGE, 100, BOX).startsWith('M0,100 ')).toBe(true);
  });
});
