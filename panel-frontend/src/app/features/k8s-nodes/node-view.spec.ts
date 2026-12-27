import { DEFAULT_K8S_NODES_SETTINGS } from './k8s-nodes-settings';
import {
  conditionUnhealthy,
  conditionView,
  cpuUsage,
  drainImpact,
  filterNodeRows,
  formatCores,
  formatTaint,
  isEmptyLabelChange,
  isProtectedLabel,
  labelChange,
  labelKeyError,
  labelListError,
  labelValueError,
  memoryUsage,
  nodeStatusView,
  podPhaseView,
  problemConditions,
  rolesText,
  splitLabels,
  splitTaints,
  taintKeyError,
  taintListError,
  taintValueError,
  toConditionRows,
  toNodeRows,
  toPodRows,
} from './node-view';
import { testNode, testPod, ts } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sNodes;

const L = 'de-DE';
const labels = DEFAULT_K8S_NODES_SETTINGS.labels;
const taints = DEFAULT_K8S_NODES_SETTINGS.taints;

describe('nodeStatusView', () => {
  it.each([
    ['ready', true, 'True', 'success', T.status.bereit],
    ['not ready', false, 'False', 'danger', T.status.nichtBereit],
    ['unknown', false, 'Unknown', 'neutral', T.status.unbekannt],
  ])('%s', (_n, ready, status, badge, text) => {
    expect(
      nodeStatusView({
        ready,
        conditions: testNode({ conditions: [{ type: 'Ready', status }] }).conditions,
      }),
    ).toEqual({ badge, text });
  });

  it('treats a missing Ready condition as unknown', () => {
    expect(nodeStatusView({ ready: false, conditions: [] }).badge).toBe('neutral');
  });
});

describe('conditionUnhealthy', () => {
  it.each([
    ['Ready', 'True', false],
    ['Ready', 'False', true],
    ['Ready', 'Unknown', true],
    ['DiskPressure', 'False', false],
    ['DiskPressure', 'True', true],
    ['DiskPressure', 'Unknown', true],
  ])('%s=%s → %s', (type, status, expected) => {
    expect(conditionUnhealthy({ type, status })).toBe(expected);
  });
});

describe('conditionView', () => {
  it.each([
    ['Ready', 'True', 'success', T.bedingung['True']],
    ['Ready', 'False', 'danger', T.bedingung['False']],
    ['Ready', 'Unknown', 'neutral', T.bedingung['Unknown']],
    ['DiskPressure', 'False', 'success', T.bedingung['False']],
    ['DiskPressure', 'True', 'warning', T.bedingung['True']],
    ['MemoryPressure', 'Unknown', 'neutral', T.bedingung['Unknown']],
    ['Custom', 'Weird', 'success', 'Weird'],
  ])('%s=%s → %s (%s)', (type, status, badge, text) => {
    expect(conditionView({ type, status })).toEqual({ badge, text });
  });
});

describe('rolesText', () => {
  it.each([
    [[], T.keineRolle],
    [['worker', 'control-plane'], 'control-plane, worker'],
  ])('%j', (roles, text) => expect(rolesText(roles)).toBe(text));
});

describe('usage', () => {
  it('formats CPU cores rounded to two decimal places', () => {
    expect(formatCores(1.236, L)).toBe('1,24');
    expect(formatCores(4, L)).toBe('4');
  });

  it('computes CPU and memory against allocatable', () => {
    const node = testNode();
    expect(cpuUsage(node, L)).toMatchObject({ percent: 25 });
    expect(cpuUsage(node, L)!.sub).toContain('4 Kerne');
    expect(memoryUsage(node, L)).toMatchObject({ percent: 25 });
  });

  it('falls back to reported percentages when allocatable is zero or missing', () => {
    const node = testNode({
      allocatable: undefined,
      usage: { cpuCores: 2, memoryBytes: 1024n, cpuPercent: 42, memoryPercent: 68 },
    });
    expect(cpuUsage(node, L)?.percent).toBe(42);
    expect(memoryUsage(node, L)?.percent).toBe(68);
  });

  it.each([
    ['no metrics', { usage: undefined }, undefined],
    ['clamps above 100', { usage: { cpuCores: 8, memoryBytes: 0n } }, 100],
    ['clamps below 0', { usage: { cpuCores: -1, memoryBytes: 0n } }, 0],
    [
      'non-finite becomes null',
      { allocatable: undefined, usage: { cpuCores: 1, memoryBytes: 0n, cpuPercent: Number.NaN } },
      null,
    ],
  ])('cpu %s', (_n, overrides, percent) => {
    const cpu = cpuUsage(testNode(overrides), L);
    expect(cpu?.percent).toBe(percent);
  });

  it.each([
    ['no metrics', { usage: undefined }, undefined],
    ['clamps above 100', { usage: { cpuCores: 0, memoryBytes: 16n * 1024n ** 3n } }, 100],
    [
      'non-finite becomes null',
      {
        allocatable: undefined,
        usage: { cpuCores: 0, memoryBytes: 1n, memoryPercent: Number.POSITIVE_INFINITY },
      },
      null,
    ],
  ])('memory %s', (_n, overrides, percent) => {
    const mem = memoryUsage(testNode(overrides), L);
    expect(mem?.percent).toBe(percent);
  });
});

describe('problemConditions', () => {
  it('excludes Ready and healthy conditions and includes True/Unknown problems', () => {
    const node = testNode({
      conditions: [
        { type: 'Ready', status: 'False' },
        { type: 'DiskPressure', status: 'True' },
        { type: 'MemoryPressure', status: 'False' },
        { type: 'NetworkUnavailable', status: 'Unknown' },
      ],
    });
    expect(problemConditions(node)).toEqual(['DiskPressure', 'NetworkUnavailable']);
  });
});

describe('toNodeRows', () => {
  it('maps server links and sorts nodes needing attention first', () => {
    const rows = toNodeRows(
      [
        testNode({ name: 'b-ready' }),
        testNode({ name: 'c-cordoned', unschedulable: true }),
        testNode({
          name: 'a-notready',
          ready: false,
          conditions: [
            { type: 'Ready', status: 'False' },
            { type: 'DiskPressure', status: 'True' },
          ],
          server: undefined,
        }),
      ],
      L,
    );
    expect(rows.map((r) => r.name)).toEqual(['a-notready', 'c-cordoned', 'b-ready']);
    expect(rows[0].problems).toEqual(['DiskPressure']);
    expect(rows[0].serverId).toBe('');
    expect(rows[2]).toMatchObject({
      serverId: 'srv-1',
      serverName: 'web-01',
      serverOnline: true,
      schedulable: true,
    });
  });

  it.each([
    ['', 2],
    ['web-01', 2],
    ['b-node', 1],
    ['10.0.0.11', 2],
    ['v1.31.2', 2],
    ['nothing', 0],
    ['control b-node', 1],
  ])('filters by "%s"', (text, count) => {
    const rows = toNodeRows([testNode({ name: 'a-node' }), testNode({ name: 'b-node' })], L);
    expect(filterNodeRows(rows, text)).toHaveLength(count);
  });

  it('marks serverOnline false when server status is not online', () => {
    const [row] = toNodeRows(
      [testNode({ server: { serverId: 's1', serverName: 'srv', status: 'offline' } })],
      L,
    );
    expect(row.serverOnline).toBe(false);
  });
});

describe('conditions and pods', () => {
  it('sorts Ready first, then unhealthy, then alphabetically and handles missing timestamps', () => {
    const rows = toConditionRows(
      testNode({
        conditions: [
          { type: 'PIDPressure', status: 'False' },
          { type: 'MemoryPressure', status: 'False' },
          { type: 'NetworkUnavailable', status: 'Unknown' },
          { type: 'DiskPressure', status: 'True' },
          { type: 'Ready', status: 'True', lastTransitionTime: ts('2026-12-07T10:00:00Z') },
        ],
      }).conditions,
      new Date('2026-12-07T12:00:00Z'),
      L,
    );
    expect(rows.map((r) => r.type)).toEqual([
      'Ready',
      'DiskPressure',
      'NetworkUnavailable',
      'MemoryPressure',
      'PIDPressure',
    ]);
    expect(rows[0].sinceExact).not.toBe('');
    expect(rows[1]).toMatchObject({ since: T.unbekannt, sinceExact: '' });
  });

  it.each([
    [{ phase: 'Running', ready: true }, 'success', T.podPhase['Running']],
    [{ phase: 'Running', ready: false }, 'warning', T.podPhase['Running']],
    [{ phase: 'Running', reason: 'CrashLoopBackOff' }, 'danger', 'CrashLoopBackOff'],
    [{ phase: 'Pending' }, 'info', T.podPhase['Pending']],
    [{ phase: 'Succeeded' }, 'neutral', T.podPhase['Succeeded']],
    [{ phase: 'Succeeded', reason: 'Completed' }, 'neutral', 'Completed'],
    [{ phase: 'Failed' }, 'danger', T.podPhase['Failed']],
    [{ phase: '' }, 'neutral', T.podPhase['Unknown']],
    [{ phase: 'CustomPhase' }, 'neutral', 'CustomPhase'],
  ])('pod %j', (pod, badge, text) => {
    expect(podPhaseView({ reason: '', ready: false, ...pod })).toEqual({ badge, text });
  });

  it('sorts pods by namespace and name and handles missing owner and createdAt', () => {
    const rows = toPodRows(
      [
        testPod({ namespace: 'b', name: 'x', ownerKind: '', createdAt: undefined }),
        testPod({ namespace: 'a', name: 'y' }),
      ],
      new Date(),
      L,
    );
    expect(rows.map((r) => r.key)).toEqual(['a/y', 'b/x']);
    expect(rows[0].owner).toBe('ReplicaSet/web-6d4b');
    expect(rows[1].owner).toBe('');
    expect(rows[1].started).toBe(T.unbekannt);
  });

  it('counts the pods a drain evicts', () => {
    expect(
      drainImpact([
        testPod(),
        testPod({ ownerKind: 'DaemonSet' }),
        testPod({ mirror: true }),
        testPod({ ownerKind: '', usesEmptyDir: true }),
        testPod({ phase: 'Succeeded' }),
        testPod({ phase: 'Failed', usesEmptyDir: true, ownerKind: '' }),
      ]),
    ).toEqual({ pods: 2, emptyDir: 1, unmanaged: 1 });
  });
});

describe('labels', () => {
  it.each([
    ['env', false],
    ['kubernetes.io/hostname', true],
    ['k8s.io/x', true],
    ['node.kubernetes.io/instance-type', true],
    ['topology.kubernetes.io/zone', true],
    ['custom.k8s.io/pool', true],
    ['node-role.kubernetes.io/worker', false],
    ['example.com/team', false],
  ])('%s protected=%s', (key, expected) => {
    expect(isProtectedLabel(key, labels)).toBe(expected);
  });

  it.each([
    ['', ''],
    ['   ', ''],
    ['env', ''],
    ['example.com/team', ''],
    ['node-role.kubernetes.io/worker', ''],
    [`${'a'.repeat(253)}/x`, ''],
    [`${'a'.repeat(254)}/x`, T.labelsDialog.schluesselFormat],
    ['-bad', T.labelsDialog.schluesselFormat],
    ['a b', T.labelsDialog.schluesselFormat],
    ['UPPER.Domain/x', T.labelsDialog.schluesselFormat],
    [`${'a'.repeat(64)}`, T.labelsDialog.schluesselFormat],
    ['kubernetes.io/hostname', T.labelsDialog.schluesselGeschuetzt],
    ['k8s.io/x', T.labelsDialog.schluesselGeschuetzt],
  ])('key %s', (key, error) => {
    expect(labelKeyError(key, labels)).toBe(error);
  });

  it.each([
    ['', ''],
    [' prod ', ''],
    ['a.b_c-d', ''],
    ['a'.repeat(63), ''],
    ['a'.repeat(64), T.labelsDialog.wertFormat],
    ['-x', T.labelsDialog.wertFormat],
    ['a/b', T.labelsDialog.wertFormat],
  ])('value %s', (value, error) => {
    expect(labelValueError(value, labels)).toBe(error);
  });

  it('splits protected labels and computes the change without touching protected keys', () => {
    const split = splitLabels({ 'kubernetes.io/hostname': 'n1', env: 'prod', team: 'a' }, labels);
    expect(split.protectedLabels.map((l) => l.key)).toEqual(['kubernetes.io/hostname']);
    expect(split.editable.map((l) => l.key)).toEqual(['env', 'team']);
    const change = labelChange(
      [...split.editable, { key: 'kubernetes.io/arch', value: 'amd64' }],
      [
        { key: 'env', value: 'staging' },
        { key: ' new ', value: ' x ' },
        { key: '', value: 'ignored' },
        { key: 'kubernetes.io/zone', value: 'eu-1' },
      ],
      labels,
    );
    expect(change).toEqual({ set: { env: 'staging', new: 'x' }, remove: ['team'] });
    expect(isEmptyLabelChange(labelChange(split.editable, split.editable, labels))).toBe(true);
    expect(isEmptyLabelChange({ set: { a: '1' }, remove: [] })).toBe(false);
    expect(isEmptyLabelChange({ set: {}, remove: ['a'] })).toBe(false);
  });

  it.each([
    [
      [
        { key: 'a', value: '' },
        { key: 'a', value: '' },
      ],
      T.labelsDialog.doppelt('a'),
    ],
    [
      [
        { key: '', value: '1' },
        { key: '   ', value: '2' },
        { key: 'a', value: '' },
      ],
      '',
    ],
    [
      Array.from({ length: 65 }, (_, i) => ({ key: `k${i}`, value: '' })),
      T.labelsDialog.zuViele(64),
    ],
  ])('list %#', (rows, error) => {
    expect(labelListError(rows, labels)).toBe(error);
  });
});

describe('taints', () => {
  it('splits protected taints', () => {
    const split = splitTaints(
      testNode({
        taints: [
          { key: 'node.kubernetes.io/unschedulable', effect: 'NoSchedule', protected: true },
          { key: 'dedicated', value: 'db', effect: 'NoExecute' },
        ],
      }).taints,
    );
    expect(split.protectedTaints).toHaveLength(1);
    expect(split.editable).toEqual([{ key: 'dedicated', value: 'db', effect: 'NoExecute' }]);
  });

  it.each([
    ['', T.taintsDialog.schluesselFehlt],
    ['   ', T.taintsDialog.schluesselFehlt],
    ['dedicated', ''],
    ['example.com/gpu', ''],
    [`${'a'.repeat(254)}/x`, T.taintsDialog.schluesselFormat],
    ['bad key', T.taintsDialog.schluesselFormat],
  ])('key "%s"', (key, error) => {
    expect(taintKeyError(key, labels)).toBe(error);
  });

  it.each([
    ['', ''],
    [' db ', ''],
    ['a'.repeat(64), T.taintsDialog.wertFormat],
    ['-x', T.taintsDialog.wertFormat],
    ['a/b', T.taintsDialog.wertFormat],
  ])('value "%s"', (value, error) => {
    expect(taintValueError(value, labels)).toBe(error);
  });

  it.each([
    [
      [
        { key: 'a', value: '', effect: 'NoSchedule' },
        { key: 'a', value: 'x', effect: 'NoSchedule' },
      ],
      T.taintsDialog.doppelt('a', 'NoSchedule'),
    ],
    [
      [
        { key: 'a', value: '', effect: 'NoSchedule' },
        { key: 'a', value: '', effect: 'NoExecute' },
      ],
      '',
    ],
    [
      [
        { key: '', value: '', effect: 'NoSchedule' },
        { key: '   ', value: '', effect: 'NoSchedule' },
      ],
      '',
    ],
    [
      Array.from({ length: 33 }, (_, i) => ({ key: `t${i}`, value: '', effect: 'NoSchedule' })),
      T.taintsDialog.zuViele(32),
    ],
  ])('list %#', (rows, error) => {
    expect(taintListError(rows, taints)).toBe(error);
  });

  it.each([
    [{ key: 'a', value: '', effect: 'NoSchedule' }, 'a:NoSchedule'],
    [{ key: 'a', value: 'b', effect: 'NoExecute' }, 'a=b:NoExecute'],
  ])('formats %j', (t, text) => expect(formatTaint(t)).toBe(text));
});
