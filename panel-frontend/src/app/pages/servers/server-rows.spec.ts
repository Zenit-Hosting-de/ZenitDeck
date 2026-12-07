import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import type { ZSort } from 'zenit-ui';
import { ServerStatus } from '../../../gen/zenitdeck/api/v1/server_pb';
import { TEXTE } from '../../i18n/texte';
import { testServer } from '../../testing/fixtures';
import { sortServerRows, toServerRows } from './server-rows';

const NOW = new Date('2026-12-07T12:00:00Z');

describe('server rows', () => {
  it('formats a server', () => {
    const [row] = toServerRows([testServer()], NOW, 'de-DE');
    expect(row).toMatchObject({
      name: 'web-01',
      status: { badge: 'success', text: TEXTE.status.online },
      labels: ['env=prod', 'rolle=web'],
      hiddenLabels: [],
      os: 'Debian GNU/Linux 13',
      kernel: '6.12.0-1-amd64',
      arch: 'amd64',
      agentVersion: '0.1.0',
      lastSeenText: 'vor 1 Minute',
    });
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
      NOW,
      'de-DE',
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
      NOW,
      'de-DE',
    );
    it.each<{ sort: ZSort | null; want: string[] }>([
      { sort: null, want: ['b', 'a', 'c'] },
      { sort: { key: 'name', direction: 'asc' }, want: ['a', 'b', 'c'] },
      { sort: { key: 'name', direction: 'desc' }, want: ['c', 'b', 'a'] },
      { sort: { key: 'status', direction: 'asc' }, want: ['a', 'c', 'b'] },
      { sort: { key: 'lastSeen', direction: 'desc' }, want: ['a', 'b', 'c'] },
    ])('sorts by $sort', ({ sort, want }) => {
      expect(sortServerRows(rows, sort).map((r) => r.name)).toEqual(want);
    });
  });
});
