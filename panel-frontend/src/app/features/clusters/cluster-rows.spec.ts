import { ClusterHealthState } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { ServerStatus } from '../../../gen/zenitdeck/api/v1/server_pb';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  driftedServerIds,
  filterDriftRows,
  healthView,
  mapLimited,
  sortClusterRows,
  toClusterRows,
  toDriftRows,
  toMemberRows,
  type HealthResult,
} from './cluster-rows';
import { testCluster, testDrift, testHealth, testMember, testMemberHealth } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.cluster;

describe('healthView', () => {
  it.each([
    [ClusterHealthState.HEALTHY, 'success', T.zustand.gesund],
    [ClusterHealthState.DEGRADED, 'warning', T.zustand.beeintraechtigt],
    [ClusterHealthState.CRITICAL, 'danger', T.zustand.kritisch],
    [ClusterHealthState.EMPTY, 'neutral', T.zustand.leer],
    [undefined, 'neutral', T.zustand.unbekannt],
  ])('%s', (state, badge, text) => {
    expect(healthView(state)).toEqual({ badge, text });
  });
});

describe('cluster rows', () => {
  it('combines clusters with health and sorts worst first', () => {
    const clusters = [
      testCluster({ id: 'a', name: 'alpha' }),
      testCluster({ id: 'b', name: 'beta' }),
      testCluster({ id: 'c', name: 'gamma', memberCount: 5 }),
    ];
    const health = new Map<string, HealthResult>([
      ['a', { state: 'ok', health: testHealth({ state: ClusterHealthState.HEALTHY }) }],
      ['b', { state: 'ok', health: testHealth({ state: ClusterHealthState.CRITICAL }) }],
    ]);
    const rows = sortClusterRows(toClusterRows(clusters, health));
    expect(rows.map((r) => r.name)).toEqual(['beta', 'gamma', 'alpha']);
    expect(rows[1]).toMatchObject({ loading: true, total: 5 });
    expect(rows[0]).toMatchObject({ online: 1, total: 2, alerts: 1, maintenance: 0 });
    const failed = toClusterRows([clusters[0]], new Map([['a', { state: 'error' }]]));
    expect(failed[0].failed).toBe(true);
  });
});

describe('member rows', () => {
  it('merges members with their health', () => {
    const now = new Date('2026-12-07T12:00:00Z');
    const rows = toMemberRows(
      [
        testMember({ serverId: 'srv-2', serverName: 'web-02', status: ServerStatus.OFFLINE }),
        testMember({
          maintenanceUntil: timestampFromDate(new Date('2026-12-07T14:00:00Z')),
          maintenanceReason: 'Kernel',
        }),
      ],
      [testMemberHealth(), testMemberHealth({ serverId: 'srv-2', hasMetrics: false, alertsFiring: 2 })],
      now,
      'de-DE',
    );
    expect(rows.map((r) => r.name)).toEqual(['web-01', 'web-02']);
    expect(rows[0]).toMatchObject({ inMaintenance: true, cpu: '12,5 %', disk: '70 %' });
    expect(rows[0].maintenanceText).toContain('Kernel');
    expect(rows[1]).toMatchObject({ inMaintenance: false, cpu: '–', alerts: 2 });
    expect(rows[1].status.text).toBe('Offline');
  });
});

describe('drift rows', () => {
  const entries = [
    testDrift(),
    testDrift({
      serverId: 'srv-2',
      serverName: 'web-02',
      inSync: false,
      diffs: [{ path: 'values.vm.swappiness', expected: '10', actual: '60' }],
    }),
    testDrift({ serverId: 'srv-3', serverName: 'web-03', inSync: false, error: 'agent offline' }),
  ];

  it('orders errors, drift, in sync', () => {
    const rows = toDriftRows(entries, 'de-DE');
    expect(rows.map((r) => r.state)).toEqual(['error', 'drift', 'inSync']);
    expect(rows[1].diffs[0].label).toBe(
      T.drift.unterschiedLabel('values.vm.swappiness', '10', '60'),
    );
    expect(rows[0].badge.text).toBe(T.drift.fehler);
  });

  it.each([
    ['all', 3],
    ['drift', 1],
    ['error', 1],
  ] as const)('filter %s', (filter, n) => {
    expect(filterDriftRows(toDriftRows(entries, 'de-DE'), filter).length).toBe(n);
  });

  it('lists the drifted servers', () => {
    expect(driftedServerIds(toDriftRows(entries, 'de-DE')).sort()).toEqual(['srv-2', 'srv-3']);
  });
});

describe('mapLimited', () => {
  it('limits concurrency and keeps the order', async () => {
    let running = 0;
    let peak = 0;
    const results = await mapLimited([1, 2, 3, 4, 5], 2, async (n) => {
      running++;
      peak = Math.max(peak, running);
      await new Promise((r) => setTimeout(r, 1));
      running--;
      if (n === 3) {
        throw new Error('boom');
      }
      return n * 2;
    });
    expect(peak).toBe(2);
    expect(results.map((r) => (r.status === 'fulfilled' ? r.value : 'x'))).toEqual([2, 4, 'x', 8, 10]);
  });
});
