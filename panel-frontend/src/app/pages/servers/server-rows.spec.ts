import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import type { ZSort } from 'zenit-ui';
import type { MetricSample } from '../../../gen/zenitdeck/agent/v1/metrics_pb';
import { ServerStatus } from '../../../gen/zenitdeck/api/v1/server_pb';
import { formatDateTime, NBSP } from '../../core/format';
import { TEXTE } from '../../i18n/texte';
import { testSample, testServer } from '../../testing/fixtures';
import { sortServerRows, toServerRows, type RowContext } from './server-rows';

const NOW = new Date('2026-12-07T12:00:00Z');
const ctx = (samples: Record<string, MetricSample> = {}): RowContext => ({
  now: NOW,
  locale: 'de-DE',
  samples: new Map(Object.entries(samples)),
  staleAfterMs: 120_000,
});

describe('server rows', () => {
  it('formats a server', () => {
    const [row] = toServerRows([testServer()], ctx());
    expect(row).toMatchObject({
      name: 'web-01',
      status: { badge: 'success', text: TEXTE.status.online },
      labels: ['env=prod', 'rolle=web'],
      hiddenLabels: [],
      os: 'Debian GNU/Linux 13',
      agentVersion: '0.1.0',
      lastSeenText: 'vor 1 Minute',
      metrics: undefined,
    });
  });

  it('formats live metrics', () => {
    const [row] = toServerRows([testServer()], ctx({ 'srv-1': testSample() }));
    expect(row.metrics).toMatchObject({
      stale: false,
      staleText: '',
      cpu: { percent: 42.5, text: `42,5${NBSP}%` },
      ram: { percent: 25, text: `25${NBSP}%`, sub: `2${NBSP}GiB / 8${NBSP}GiB` },
      disk: { percent: 90, text: `90${NBSP}%`, sub: '/var' },
      netRxText: `2${NBSP}KiB/s`,
      netTxText: `512${NBSP}B/s`,
      loadText: '0,52 · 0,40 · 0,31',
      uptimeText: `3${NBSP}d 4${NBSP}h`,
    });
  });

  it('marks outdated samples', () => {
    const [row] = toServerRows([testServer()], ctx({ 'srv-1': testSample(new Date('2026-12-07T11:00:00Z')) }));
    expect(row.metrics?.stale).toBe(true);
    expect(row.metrics?.staleText).toBe(
      TEXTE.server.veraltet(formatDateTime(new Date('2026-12-07T11:00:00Z'), 'de-DE')),
    );
  });

  it('collapses labels beyond three and handles missing data', () => {
    const [row] = toServerRows(
      [
        testServer({
          labels: { a: '1', b: '2', c: '3', d: '4' },
          inventory: undefined,
          lastSeenAt: undefined,
          agentVersion: '',
          status: ServerStatus.UNSPECIFIED,
        }),
      ],
      ctx(),
    );
    expect(row.labels).toEqual(['a=1', 'b=2', 'c=3']);
    expect(row.hiddenLabels).toEqual(['d=4']);
    expect(row.os).toBe(TEXTE.server.unbekannt);
    expect(row.agentVersion).toBe(TEXTE.server.unbekannt);
    expect(row.lastSeenText).toBe(TEXTE.server.nie);
    expect(row.status.text).toBe(TEXTE.status.unbekannt);
  });

  describe('sortServerRows', () => {
    const rows = toServerRows(
      [
        testServer({ id: '1', name: 'b', status: ServerStatus.OFFLINE, lastSeenAt: timestampFromDate(new Date('2026-12-07T10:00:00Z')) }),
        testServer({ id: '2', name: 'a', status: ServerStatus.ONLINE, lastSeenAt: timestampFromDate(new Date('2026-12-07T11:00:00Z')) }),
        testServer({ id: '3', name: 'c', status: ServerStatus.ONLINE, lastSeenAt: undefined }),
      ],
      ctx({
        '1': testSample(undefined, { cpuPercent: 80, load1: 1, uptimeSeconds: 10n }),
        '2': testSample(undefined, { cpuPercent: 5, load1: 3, uptimeSeconds: 20n, net: [] }),
      }),
    );
    it.each<{ sort: ZSort | null; want: string[] }>([
      { sort: null, want: ['b', 'a', 'c'] },
      { sort: { key: 'name', direction: 'asc' }, want: ['a', 'b', 'c'] },
      { sort: { key: 'name', direction: 'desc' }, want: ['c', 'b', 'a'] },
      { sort: { key: 'status', direction: 'asc' }, want: ['a', 'c', 'b'] },
      { sort: { key: 'lastSeen', direction: 'desc' }, want: ['a', 'b', 'c'] },
      { sort: { key: 'cpu', direction: 'desc' }, want: ['b', 'a', 'c'] },
      { sort: { key: 'cpu', direction: 'asc' }, want: ['a', 'b', 'c'] },
      { sort: { key: 'load', direction: 'desc' }, want: ['a', 'b', 'c'] },
      { sort: { key: 'uptime', direction: 'asc' }, want: ['b', 'a', 'c'] },
      { sort: { key: 'net', direction: 'desc' }, want: ['b', 'a', 'c'] },
      { sort: { key: 'ram', direction: 'desc' }, want: ['a', 'b', 'c'] },
      { sort: { key: 'disk', direction: 'asc' }, want: ['a', 'b', 'c'] },
    ])('sorts by $sort.key $sort.direction', ({ sort, want }) => {
      expect(sortServerRows(rows, sort).map((r) => r.name)).toEqual(want);
    });
  });
});
