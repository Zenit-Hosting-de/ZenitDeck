import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  filterFleetRows,
  fleetSummary,
  runLimited,
  sortFleetRows,
  toFleetRows,
} from './fleet-rows';
import { testServerUpdates } from './testing';
import { TEXTE } from '../../i18n/texte';

const NOW = new Date('2026-12-07T12:00:00Z');
const SERVERS = [
  testServerUpdates({
    serverId: 'a',
    serverName: 'web-01',
    securityCount: 2,
    totalCount: 5,
    updates: [],
  }),
  testServerUpdates({
    serverId: 'b',
    serverName: 'db-01',
    securityCount: 0,
    totalCount: 3,
    rebootRequired: true,
    updates: [],
  }),
  testServerUpdates({
    serverId: 'c',
    serverName: 'mail-01',
    securityCount: 0,
    totalCount: 0,
    connected: false,
    refreshedAt: undefined,
    updates: [],
  }),
  testServerUpdates({
    serverId: 'd',
    serverName: '',
    securityCount: 7,
    totalCount: 9,
    refreshedAt: timestampFromDate(new Date('2026-12-06T12:00:00Z')),
    updates: [],
  }),
];

describe('fleet rows', () => {
  const rows = toFleetRows(SERVERS, NOW, 'de-DE');

  it('converts servers', () => {
    expect(rows[0]).toMatchObject({
      id: 'a',
      name: 'web-01',
      security: 2,
      total: 5,
      refreshedText: 'vor 5 Minuten',
    });
    expect(rows[2].refreshedText).toBe(TEXTE.updates.flotte.nie);
    expect(rows[2].refreshedTitle).toBe('');
    expect(rows[3].name).toBe('d');
  });

  it.each([
    { filter: 'all' as const, want: ['a', 'b', 'c', 'd'] },
    { filter: 'security' as const, want: ['a', 'd'] },
    { filter: 'reboot' as const, want: ['b'] },
  ])('filters $filter', ({ filter, want }) => {
    expect(filterFleetRows(rows, filter).map((r) => r.id)).toEqual(want);
  });

  it.each([
    { name: 'default', sort: null, want: ['d', 'a', 'b', 'c'] },
    {
      name: 'name asc',
      sort: { key: 'name', direction: 'asc' as const },
      want: ['d', 'b', 'c', 'a'],
    },
    {
      name: 'total desc',
      sort: { key: 'total', direction: 'desc' as const },
      want: ['d', 'a', 'b', 'c'],
    },
    {
      name: 'reboot desc',
      sort: { key: 'reboot', direction: 'desc' as const },
      want: ['b', 'd', 'c', 'a'],
    },
    {
      name: 'refreshed asc',
      sort: { key: 'refreshed', direction: 'asc' as const },
      want: ['c', 'd', 'b', 'a'],
    },
    {
      name: 'connected asc',
      sort: { key: 'connected', direction: 'asc' as const },
      want: ['c', 'd', 'b', 'a'],
    },
  ])('sorts $name', ({ sort, want }) => {
    expect(sortFleetRows(rows, sort).map((r) => r.id)).toEqual(want);
  });

  it('summarises', () => {
    expect(fleetSummary(rows)).toEqual({ servers: 4, security: 2, reboot: 1 });
  });
});

describe('runLimited', () => {
  it('bounds concurrency and keeps order', async () => {
    let running = 0;
    let peak = 0;
    const results = await runLimited([1, 2, 3, 4, 5], 2, async (n) => {
      running++;
      peak = Math.max(peak, running);
      await new Promise((r) => setTimeout(r, 1));
      running--;
      if (n === 3) {
        throw new Error('three');
      }
      return n * 10;
    });
    expect(peak).toBe(2);
    expect(results.map((r) => (r.ok ? r.value : 'err'))).toEqual([10, 20, 'err', 40, 50]);
  });

  it('handles no items and a limit below one', async () => {
    expect(await runLimited([], 4, async () => 1)).toEqual([]);
    expect(await runLimited([1], 0, async (n) => n)).toEqual([{ ok: true, value: 1 }]);
  });
});
