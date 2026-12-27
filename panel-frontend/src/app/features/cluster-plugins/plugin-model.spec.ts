import { create } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import {
  CephOsdSchema,
  PatroniMemberSchema,
  PluginHealthState,
  RedisMasterSchema,
  type PatroniStatus,
} from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import {
  actionError,
  cephCapacity,
  cephHealthBadge,
  hostPort,
  isRunning,
  osdName,
  osdRows,
  patroniCandidates,
  patroniStateBadge,
  redisMasterBadge,
  serverNames,
  sortKeepalivedMembers,
  sortMembers,
  sortPatroniMembers,
  sortPveNodes,
  stateView,
  vipRows,
} from './plugin-model';
import { isPluginClusterType } from './cluster-plugin-status';
import { keepalivedStatus, patroniStatus, pveStatus } from './testing';
import { TEXTE } from '../../i18n/texte';

describe('stateView', () => {
  it.each([
    [PluginHealthState.HEALTHY, 'success', 'Gesund'],
    [PluginHealthState.DEGRADED, 'warning', 'Beeinträchtigt'],
    [PluginHealthState.CRITICAL, 'danger', 'Kritisch'],
    [PluginHealthState.EMPTY, 'neutral', 'Keine Mitglieder'],
    [PluginHealthState.UNKNOWN, 'neutral', 'Unbekannt'],
    [PluginHealthState.UNSPECIFIED, 'neutral', 'Unbekannt'],
  ])('%s → %s', (state, badge, text) => {
    expect(stateView(state)).toEqual({ badge, text });
  });
});

describe('isPluginClusterType', () => {
  it.each([
    ['proxmox', true],
    ['ceph', true],
    ['ha-keepalived', true],
    ['ha-patroni', true],
    ['ha-redis-sentinel', true],
    ['k3s', false],
    ['generic', false],
    ['', false],
  ])('%s → %s', (type, expected) => {
    expect(isPluginClusterType(type)).toBe(expected);
  });
});

describe('sorting', () => {
  it('puts unhealthy members first', () => {
    const sorted = sortMembers([
      { serverId: 'a', serverName: 'b', healthy: true, reasons: [] },
      { serverId: 'c', serverName: 'z', healthy: false, reasons: [] },
      { serverId: 'd', serverName: 'a', healthy: true, reasons: [] },
    ] as never);
    expect(sorted.map((m) => m.serverName)).toEqual(['z', 'a', 'b']);
  });

  it('puts offline PVE nodes first', () => {
    const d = pveStatus().detail;
    const nodes = d.case === 'pve' ? d.value.nodes : [];
    expect(sortPveNodes(nodes).map((n) => n.name)).toEqual(['pve3', 'pve1', 'pve2']);
  });

  it('sorts keepalived members by priority', () => {
    const d = keepalivedStatus().detail;
    const members = d.case === 'keepalived' ? d.value.members : [];
    expect(sortKeepalivedMembers(members).map((m) => m.serverName)).toEqual(['lb-01', 'lb-02']);
  });
});

describe('osdRows', () => {
  const osd = (id: number, up: boolean, inn: boolean) =>
    create(CephOsdSchema, { id, name: `osd.${id}`, up, in: inn, crushWeight: 1.5 });

  it.each([
    ['up/in', true, true, 'success', true, false, false],
    ['up/out', true, false, 'warning', false, true, true],
    ['down/in', false, true, 'danger', true, false, false],
    ['down/out', false, false, 'danger', false, true, true],
  ])('%s', (_n, up, inn, badge, canOut, canIn, canPurge) => {
    const [row] = osdRows([osd(7, up, inn)], 'de-DE');
    expect(row).toMatchObject({ name: 'osd.7', badge, canOut, canIn, canPurge, weight: '1,5' });
  });

  it('sorts problem OSDs first and uses osd.<id> as name', () => {
    const rows = osdRows(
      [osd(1, true, true), create(CephOsdSchema, { id: 0, name: 'weird', up: true, in: false })],
      'de-DE',
    );
    expect(rows.map((r) => r.name)).toEqual(['osd.0', 'osd.1']);
  });
});

describe('ceph helpers', () => {
  it.each([
    ['HEALTH_OK', 'success'],
    ['HEALTH_WARN', 'warning'],
    ['HEALTH_ERR', 'danger'],
    ['', 'neutral'],
  ])('health %s → %s', (h, badge) => {
    expect(cephHealthBadge(h)).toBe(badge);
  });

  it('formats the capacity', () => {
    expect(cephCapacity(0n, 0n, 'de-DE')).toEqual({ text: '–', percent: undefined });
    const c = cephCapacity(3n * 1024n ** 3n, 300n * 1024n ** 3n, 'de-DE');
    expect(c.percent).toBe(1);
    expect(c.text).toBe('3\u00a0GiB von 300\u00a0GiB');
  });
});

describe('vipRows', () => {
  it('names holders and flags missing and split brain', () => {
    const s = keepalivedStatus().detail;
    if (s.case !== 'keepalived') {
      throw new Error('fixture');
    }
    s.value.vips.push({ ...s.value.vips[0], instance: 'VI_3', holderServerIds: ['srv-1', 'srv-2'] });
    const rows = vipRows(s.value, new Map([['srv-1', 'lb-01'], ['srv-2', 'lb-02']]));
    expect(rows.map((r) => [r.holders, r.badge, r.problem])).toEqual([
      ['lb-01', 'success', ''],
      ['Niemand', 'danger', 'Niemand'],
      ['lb-01, lb-02', 'danger', 'Split-Brain'],
    ]);
  });
});

describe('patroni helpers', () => {
  const status = (): PatroniStatus => {
    const d = patroniStatus().detail;
    if (d.case !== 'patroni') {
      throw new Error('fixture');
    }
    return d.value;
  };

  it('offers running replicas as candidates', () => {
    expect(patroniCandidates(status())).toEqual(['pg1']);
  });

  it.each([
    ['leader running', 'pg2', 'running', 0n, 'success'],
    ['replica streaming', 'pg1', 'streaming', 0n, 'success'],
    ['replica lagging', 'pg1', 'streaming', 100n, 'warning'],
    ['stopped', 'pg1', 'stopped', 0n, 'danger'],
  ])('%s', (_n, name, state, lag, badge) => {
    const m = create(PatroniMemberSchema, { name, state, lagBytes: lag });
    expect(patroniStateBadge(m, 'pg2', 10)).toBe(badge);
  });
});

describe('redis helpers', () => {
  const master = (over: Record<string, unknown> = {}) =>
    create(RedisMasterSchema, { name: 'm', flags: ['master'], numReplicas: 1, quorumOk: true, ok: true, ...over });

  it.each([
    ['ok', master(), 'success'],
    ['o_down', master({ flags: ['master', 'o_down'] }), 'danger'],
    ['not ok', master({ ok: false }), 'danger'],
    ['s_down', master({ flags: ['master', 's_down'] }), 'warning'],
    ['no quorum', master({ quorumOk: false }), 'warning'],
    ['no replica', master({ numReplicas: 0 }), 'warning'],
  ])('%s', (_n, m, badge) => {
    expect(redisMasterBadge(m)).toBe(badge);
  });

  it.each([
    ['10.0.0.1', 6379, '10.0.0.1:6379'],
    ['fd00::1', 6379, '[fd00::1]:6379'],
    ['', 0, '–'],
  ])('hostPort %s', (ip, port, expected) => {
    expect(hostPort(ip, port)).toBe(expected);
  });
});

describe('additional plugin-model helpers', () => {
  it('maps serverNames with serverId fallback for empty names', () => {
    const names = serverNames([
      { serverId: 's1', serverName: 'alpha', healthy: true, reasons: [] },
      { serverId: 's2', serverName: '', healthy: false, reasons: [] },
    ] as never);
    expect([...names.entries()]).toEqual([
      ['s1', 'alpha'],
      ['s2', 's2'],
    ]);
    expect(serverNames([]).size).toBe(0);
  });

  it('sorts members by serverId when serverName is empty', () => {
    const sorted = sortMembers([
      { serverId: 's-b', serverName: '', healthy: true, reasons: [] },
      { serverId: 's-a', serverName: '', healthy: true, reasons: [] },
    ] as never);
    expect(sorted.map((m) => m.serverId)).toEqual(['s-a', 's-b']);
  });

  it('breaks ties in sortPveNodes by name and sortKeepalivedMembers by serverName', () => {
    const nodes = sortPveNodes([
      { name: 'pve-b', nodeId: 1, online: true },
      { name: 'pve-a', nodeId: 1, online: true },
    ] as never);
    expect(nodes.map((n) => n.name)).toEqual(['pve-a', 'pve-b']);

    const members = sortKeepalivedMembers([
      { serverId: '2', serverName: 'lb-b', priority: 100 },
      { serverId: '1', serverName: 'lb-a', priority: 100 },
    ] as never);
    expect(members.map((m) => m.serverName)).toEqual(['lb-a', 'lb-b']);
  });

  it('formats osdName, status text, and handles negative capacity total', () => {
    expect(osdName(0)).toBe('osd.0');
    expect(osdName(42)).toBe('osd.42');
    const rows = osdRows(
      [
        create(CephOsdSchema, { id: 2, up: false, in: false, crushWeight: 1 }),
        create(CephOsdSchema, { id: 1, up: false, in: true, crushWeight: 1 }),
      ],
      'de-DE',
    );
    expect(rows.map((r) => [r.name, r.status])).toEqual([
      ['osd.1', 'down · in'],
      ['osd.2', 'down · out'],
    ]);
    expect(cephCapacity(10n, -1n, 'de-DE')).toEqual({ text: '–', percent: undefined });
  });

  it('keeps unknown holder ids in vipRows', () => {
    const rows = vipRows(
      {
        vips: [{ address: '10.0.0.5', instance: 'VI_X', virtualRouterId: 10, interface: 'eth0', holderServerIds: ['raw-id'] }],
        members: [],
      } as never,
      new Map(),
    );
    expect(rows[0]).toMatchObject({ holders: 'raw-id', badge: 'success', problem: '' });
  });

  it('handles patroni running states, leader sorting, and lag boundary', () => {
    expect(isRunning('running')).toBe(true);
    expect(isRunning('streaming')).toBe(true);
    expect(isRunning('stopped')).toBe(false);
    expect(isRunning('')).toBe(false);
    expect(isRunning('RUNNING')).toBe(false);

    const sorted = sortPatroniMembers({
      leader: 'pg-z',
      members: [
        create(PatroniMemberSchema, { name: 'pg-b', state: 'streaming' }),
        create(PatroniMemberSchema, { name: 'pg-z', state: 'running' }),
        create(PatroniMemberSchema, { name: 'pg-a', state: 'streaming' }),
      ],
    } as never);
    expect(sorted.map((m) => m.name)).toEqual(['pg-z', 'pg-a', 'pg-b']);

    // Leader with high lag stays success; replica lag === lagWarn stays success; lagWarn + 1 warns.
    expect(patroniStateBadge(create(PatroniMemberSchema, { name: 'pg-z', state: 'running', lagBytes: 999n }), 'pg-z', 10)).toBe('success');
    expect(patroniStateBadge(create(PatroniMemberSchema, { name: 'pg-a', state: 'streaming', lagBytes: 10n }), 'pg-z', 10)).toBe('success');
    expect(patroniStateBadge(create(PatroniMemberSchema, { name: 'pg-a', state: 'streaming', lagBytes: 11n }), 'pg-z', 10)).toBe('warning');
  });

  it('formats actionError for ConnectError, network TypeError, wrapped network ConnectError, and generic Error', () => {
    expect(actionError(new ConnectError('not safe', Code.FailedPrecondition))).toEqual({
      message: TEXTE.fehler.ungueltig,
      detail: 'not safe',
    });
    expect(actionError(new TypeError('Failed to fetch'))).toEqual({
      message: TEXTE.fehler.netzwerk,
      detail: '',
    });
    expect(
      actionError(new ConnectError('Failed to fetch', Code.Unavailable, undefined, undefined, new TypeError('Failed to fetch'))),
    ).toEqual({
      message: TEXTE.fehler.netzwerk,
      detail: '',
    });
    expect(actionError(new Error('boom'))).toEqual({
      message: TEXTE.fehler.allgemein,
      detail: '',
    });
  });
});
