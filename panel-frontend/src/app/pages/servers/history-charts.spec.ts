import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { PointSchema, SeriesSchema, type Series } from '../../../gen/zenitdeck/api/v1/metrics_pb';
import { TEXTE } from '../../i18n/texte';
import { buildHistoryCharts, diskMountpoint } from './history-charts';

const series = (name: string, unit: string, values: number[]): Series =>
  create(SeriesSchema, {
    name,
    unit,
    points: values.map((value, i) =>
      create(PointSchema, { time: timestampFromDate(new Date(Date.UTC(2026, 11, 7, 12, i))), value }),
    ),
  });

describe('history charts', () => {
  it.each([
    { name: 'disk_used_percent{mountpoint=/}', want: '/' },
    { name: 'disk_used_percent{mountpoint=/var/lib}', want: '/var/lib' },
    { name: 'disk_used_percent_max', want: undefined },
    { name: 'cpu', want: undefined },
  ])('diskMountpoint($name)', ({ name, want }) => {
    expect(diskMountpoint(name)).toBe(want);
  });

  it('groups the series into charts', () => {
    const charts = buildHistoryCharts([
      series('cpu', 'percent', [10, 20]),
      series('mem_used', 'bytes', [1, 2]),
      series('net_rx', 'bytes_per_second', [5]),
      series('disk_used_percent{mountpoint=/var}', 'percent', [70]),
      series('disk_used_percent{mountpoint=/}', 'percent', [50]),
      series('load1', 'load', [0.5]),
    ]);
    expect(charts.map((c) => c.key)).toEqual(['cpu', 'ram', 'disk', 'net', 'io', 'load']);
    const byKey = new Map(charts.map((c) => [c.key, c]));
    expect(byKey.get('cpu')).toMatchObject({ unit: 'percent', yMax: 100, title: TEXTE.detail.diagramm.cpu });
    expect(byKey.get('cpu')?.series[0].points.map((p) => p.value)).toEqual([10, 20]);
    expect(byKey.get('disk')?.series.map((s) => s.label)).toEqual(['/', '/var']);
    expect(byKey.get('ram')?.series.map((s) => s.points.length)).toEqual([2, 0, 0]);
    expect(byKey.get('io')?.series.every((s) => s.points.length === 0)).toBe(true);
  });
});
