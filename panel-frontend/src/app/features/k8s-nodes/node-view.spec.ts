import { DEFAULT_K8S_NODES_SETTINGS } from './k8s-nodes-settings';
import {
  conditionView,
  cpuUsage,
  drainImpact,
  filterNodeRows,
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
  rolesText,
  splitLabels,
  splitTaints,
  taintKeyError,
  taintListError,
  toConditionRows,
  toNodeRows,
  toPodRows,
} from './node-view';
import { testNode, testPod } from './testing';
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

describe('conditionView', () => {
  it.each([
    ['Ready', 'True', 'success'],
    ['Ready', 'False', 'danger'],
    ['DiskPressure', 'False', 'success'],
    ['DiskPressure', 'True', 'warning'],
    ['MemoryPressure', 'Unknown', 'neutral'],
  ])('%s=%s → %s', (type, status, badge) => {
    expect(conditionView({ type, status }).badge).toBe(badge);
  });
});

describe('rolesText', () => {
  it.each([
    [[], T.keineRolle],
    [['worker', 'control-plane'], 'control-plane, worker'],
  ])('%j', (roles, text) => expect(rolesText(roles)).toBe(text));
});

describe('usage', () => {
  it('computes CPU and memory against allocatable', () => {
    const node = testNode();
    expect(cpuUsage(node, L)).toMatchObject({ percent: 25 });
    expect(cpuUsage(node, L)!.sub).toContain('4 Kerne');
    expect(memoryUsage(node, L)).toMatchObject({ percent: 25 });
  });

  it.each([
    ['no metrics', { usage: undefined }, undefined],
    ['clamps above 100', { usage: { cpuCores: 8, memoryBytes: 0n } }, 100],
  ])('%s', (_n, overrides, percent) => {
    const cpu = cpuUsage(testNode(overrides), L);
    expect(cpu?.percent).toBe(percent);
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
    ['nothing', 0],
    ['control b-node', 1],
  ])('filters by "%s"', (text, count) => {
    const rows = toNodeRows([testNode({ name: 'a-node' }), testNode({ name: 'b-node' })], L);
    expect(filterNodeRows(rows, text)).toHaveLength(count);
  });
});

describe('conditions and pods', () => {
  it('sorts Ready first, then unhealthy', () => {
    const rows = toConditionRows(
      testNode({
        conditions: [
          { type: 'MemoryPressure', status: 'False' },
          { type: 'DiskPressure', status: 'True' },
          { type: 'Ready', status: 'True' },
        ],
      }).conditions,
      new Date('2026-12-07T12:00:00Z'),
      L,
    );
    expect(rows.map((r) => r.type)).toEqual(['Ready', 'DiskPressure', 'MemoryPressure']);
  });

  it.each([
    [{ phase: 'Running', ready: true }, 'success', T.podPhase['Running']],
    [{ phase: 'Running', ready: false }, 'warning', T.podPhase['Running']],
    [{ phase: 'Running', reason: 'CrashLoopBackOff' }, 'danger', 'CrashLoopBackOff'],
    [{ phase: 'Pending' }, 'info', T.podPhase['Pending']],
    [{ phase: 'Failed' }, 'danger', T.podPhase['Failed']],
  ])('pod %j', (pod, badge, text) => {
    expect(podPhaseView({ reason: '', ready: false, ...pod })).toEqual({ badge, text });
  });

  it('sorts pods by namespace and name', () => {
    const rows = toPodRows(
      [testPod({ namespace: 'b', name: 'x' }), testPod({ namespace: 'a', name: 'y' })],
      new Date(),
      L,
    );
    expect(rows.map((r) => r.key)).toEqual(['a/y', 'b/x']);
    expect(rows[0].owner).toBe('ReplicaSet/web-6d4b');
  });

  it('counts the pods a drain evicts', () => {
    expect(
      drainImpact([
        testPod(),
        testPod({ ownerKind: 'DaemonSet' }),
        testPod({ mirror: true }),
        testPod({ ownerKind: '', usesEmptyDir: true }),
        testPod({ phase: 'Succeeded' }),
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
    ['node-role.kubernetes.io/worker', false],
    ['example.com/team', false],
  ])('%s protected=%s', (key, expected) => {
    expect(isProtectedLabel(key, labels)).toBe(expected);
  });

  it.each([
    ['env', ''],
    ['example.com/team', ''],
    ['node-role.kubernetes.io/worker', ''],
    ['-bad', T.labelsDialog.schluesselFormat],
    ['a b', T.labelsDialog.schluesselFormat],
    ['UPPER.Domain/x', T.labelsDialog.schluesselFormat],
    [`${'a'.repeat(64)}`, T.labelsDialog.schluesselFormat],
    ['kubernetes.io/hostname', T.labelsDialog.schluesselGeschuetzt],
  ])('key %s', (key, error) => {
    expect(labelKeyError(key, labels)).toBe(error);
  });

  it.each([
    ['', ''],
    ['prod', ''],
    ['a.b_c-d', ''],
    ['-x', T.labelsDialog.wertFormat],
    ['a/b', T.labelsDialog.wertFormat],
  ])('value %s', (value, error) => {
    expect(labelValueError(value, labels)).toBe(error);
  });

  it('splits protected labels and computes the change', () => {
    const split = splitLabels({ 'kubernetes.io/hostname': 'n1', env: 'prod', team: 'a' }, labels);
    expect(split.protectedLabels.map((l) => l.key)).toEqual(['kubernetes.io/hostname']);
    expect(split.editable.map((l) => l.key)).toEqual(['env', 'team']);
    const change = labelChange(
      split.editable,
      [
        { key: 'env', value: 'staging' },
        { key: ' new ', value: ' x ' },
        { key: '', value: 'ignored' },
      ],
      labels,
    );
    expect(change).toEqual({ set: { env: 'staging', new: 'x' }, remove: ['team'] });
    expect(isEmptyLabelChange(labelChange(split.editable, split.editable, labels))).toBe(true);
  });

  it.each([
    [
      [
        { key: 'a', value: '' },
        { key: 'a', value: '' },
      ],
      T.labelsDialog.doppelt('a'),
    ],
    [[{ key: 'a', value: '' }], ''],
  ])('list %j', (rows, error) => {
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
    ['dedicated', ''],
    ['bad key', T.taintsDialog.schluesselFormat],
  ])('key "%s"', (key, error) => {
    expect(taintKeyError(key, labels)).toBe(error);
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
  ])('list %#', (rows, error) => {
    expect(taintListError(rows, taints)).toBe(error);
  });

  it.each([
    [{ key: 'a', value: '', effect: 'NoSchedule' }, 'a:NoSchedule'],
    [{ key: 'a', value: 'b', effect: 'NoExecute' }, 'a=b:NoExecute'],
  ])('formats %j', (t, text) => expect(formatTaint(t)).toBe(text));
});
