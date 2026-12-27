import { create } from '@bufbuild/protobuf';
import {
  K8sHealthState,
  K8sMetricSeriesSchema,
} from '../../../gen/zenitdeck/api/v1/k8smonitoring_pb';
import { DEFAULT_K8S_MONITORING_SETTINGS } from './k8s-monitoring-settings';
import {
  CHARTS,
  chartFields,
  chartSeries,
  healthStateView,
  kindOptions,
  pathCommands,
  problemLink,
  rangeOf,
  severityView,
  summaryMetrics,
  toCertificateRows,
  toProblemRows,
} from './monitoring-view';
import { testHealth, testProblem, ts } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sMonitoring;

const L = 'de-DE';
const S = DEFAULT_K8S_MONITORING_SETTINGS;
const explorerOff = { ...S.explorer, enabled: false };
const explorerOn = { ...S.explorer, enabled: true };

describe('healthStateView', () => {
  it.each([
    [K8sHealthState.HEALTHY, 'success', T.zustand.healthy],
    [K8sHealthState.WARNING, 'warning', T.zustand.warning],
    [K8sHealthState.CRITICAL, 'danger', T.zustand.critical],
    [K8sHealthState.UNREACHABLE, 'danger', T.zustand.unreachable],
    [K8sHealthState.UNKNOWN, 'neutral', T.zustand.unknown],
    [K8sHealthState.UNSPECIFIED, 'neutral', T.zustand.unknown],
  ])('%s', (state, badge, text) => expect(healthStateView(state)).toEqual({ badge, text }));
});

describe('summaryMetrics', () => {
  it('lists nodes, pods, usage, PVCs and events', () => {
    const m = summaryMetrics(testHealth(), L);
    expect(m.map((x) => x.key)).toEqual(['nodes', 'pods', 'cpu', 'memory', 'pvcs', 'events']);
    expect(m[0]).toMatchObject({ value: '2 von 3', sub: '1 nicht bereit' });
    expect(m[1].sub).toBe('2 wartend · 2 fehlerhaft');
    expect(m[2].percent).toBe(25);
    expect(m[3].percent).toBe(25);
    expect(m[5].value).toBe('1,5 / min');
  });

  it('leaves out usage without metrics', () => {
    const keys = summaryMetrics(testHealth({ metricsAvailable: false }), L).map((x) => x.key);
    expect(keys).not.toContain('cpu');
    expect(keys).not.toContain('memory');
  });

  it('gives no bar when allocatable is unknown', () => {
    const m = summaryMetrics(testHealth({ cpuAllocatableCores: 0 }), L);
    expect(m.find((x) => x.key === 'cpu')?.percent).toBeNull();
  });
});

describe('pathCommands', () => {
  it.each([
    [
      '/kubernetes/{cluster}/nodes/{name}',
      { cluster: 'k1', name: 'n/1' },
      ['/', 'kubernetes', 'k1', 'nodes', 'n/1'],
    ],
    ['/kubernetes/{cluster}/nodes/{name}', { cluster: 'k1' }, undefined],
    ['', { cluster: 'k1' }, undefined],
  ])('%s', (template, values, expected) => {
    expect(pathCommands(template, values)).toEqual(expected);
  });
});

describe('problemLink', () => {
  it.each([
    [
      'node problem',
      { kind: 'node_not_ready', name: 'node-02' },
      S.explorer,
      ['/', 'kubernetes', 'k1', 'nodes', 'node-02'],
    ],
    [
      'pod without explorer',
      { kind: 'pod_crashloop', namespace: 'ns', name: 'p' },
      explorerOff,
      undefined,
    ],
    [
      'pod with explorer',
      { kind: 'pod_crashloop', namespace: 'ns', name: 'p' },
      explorerOn,
      ['/', 'kubernetes', 'k1', 'explorer', 'core', 'v1', 'pods', 'ns', 'p'],
    ],
    [
      'pvc with explorer',
      { kind: 'pvc_pending', namespace: 'ns', name: 'data' },
      explorerOn,
      ['/', 'kubernetes', 'k1', 'explorer', 'core', 'v1', 'persistentvolumeclaims', 'ns', 'data'],
    ],
    [
      'warning events',
      { kind: 'warning_events', namespace: 'ns', name: 'x' },
      explorerOn,
      undefined,
    ],
  ])('%s', (_n, p, explorer, expected) => {
    expect(problemLink({ namespace: '', node: '', ...p }, 'k1', explorer)).toEqual(expected);
  });
});

describe('toProblemRows', () => {
  const now = new Date('2026-12-07T12:00:00Z');

  it('sorts by severity, then age, and links nodes of pod problems', () => {
    const rows = toProblemRows(
      [
        testProblem({ name: 'b', since: ts('2026-12-07T10:00:00Z') }),
        testProblem({
          kind: 'node_not_ready',
          severity: 'critical',
          name: 'node-02',
          node: '',
          namespace: '',
        }),
        testProblem({ name: 'a', since: ts('2026-12-07T09:00:00Z') }),
        testProblem({ kind: 'warning_events', severity: 'info', name: '', value: 0 }),
      ],
      'k1',
      S,
      now,
      L,
    );
    expect(rows.map((r) => r.object)).toEqual(['node-02', 'a', 'b', '']);
    expect(rows[0].link).toEqual(['/', 'kubernetes', 'k1', 'nodes', 'node-02']);
    expect(rows[1].nodeLink).toEqual(['/', 'kubernetes', 'k1', 'nodes', 'node-02']);
    expect(rows[1].value).toBe('12');
    expect(rows[3].value).toBe('');
    expect(rows[1].kindText).toBe(T.arten['pod_crashloop']);
  });

  it('cuts at maxProblems', () => {
    const rows = toProblemRows(
      [testProblem(), testProblem(), testProblem()],
      'k1',
      { ...S, maxProblems: 2 },
      now,
      L,
    );
    expect(rows).toHaveLength(2);
  });

  it('builds the kind filter with counts', () => {
    const rows = toProblemRows(
      [testProblem(), testProblem(), testProblem({ kind: 'pvc_pending' })],
      'k1',
      S,
      now,
      L,
    );
    expect(kindOptions(rows)).toEqual([
      { value: '', label: `${T.probleme.alle} (3)` },
      { value: 'pod_crashloop', label: `${T.arten['pod_crashloop']} (2)` },
      { value: 'pvc_pending', label: `${T.arten['pvc_pending']} (1)` },
    ]);
  });
});

describe('charts', () => {
  it.each([
    ['1h', 3600],
    ['7d', 604800],
    ['nonsense', 3600],
  ])('range %s', (key, seconds) => {
    const now = new Date('2026-12-07T12:00:00Z');
    const r = rangeOf(key, now, S.rangeSeconds);
    expect((r.to.getTime() - r.from.getTime()) / 1000).toBe(seconds);
  });

  it('maps series onto the charts and drops invalid points', () => {
    const series = [
      create(K8sMetricSeriesSchema, {
        field: 'cpu_percent',
        object: '',
        unit: 'percent',
        points: [
          { time: ts('2026-12-07T11:00:00Z'), value: 20 },
          { value: 30 },
          { time: ts('2026-12-07T11:01:00Z'), value: Number.NaN },
        ],
      }),
      create(K8sMetricSeriesSchema, {
        field: 'cpu_percent',
        object: 'node-01',
        points: [{ time: ts('2026-12-07T11:00:00Z'), value: 99 }],
      }),
    ];
    const usage = chartSeries(CHARTS[0], series);
    expect(usage.map((s) => s.label)).toEqual(['CPU', 'Arbeitsspeicher']);
    expect(usage[0].points).toEqual([{ time: new Date('2026-12-07T11:00:00Z'), value: 20 }]);
    expect(usage[1].points).toEqual([]);
    expect(chartFields()).toHaveLength(6);
  });
});

describe('toCertificateRows', () => {
  it('sorts by expiry and colours the days left at 7 and 30 day boundaries', () => {
    const rows = toCertificateRows(
      testHealth({
        certificates: [
          { source: 'a', daysLeft: 30 },
          { source: 'b', daysLeft: 6, isCa: true },
          { source: 'c', daysLeft: 7 },
          { source: 'd', daysLeft: 29 },
        ],
      }),
      L,
    );
    expect(rows.map((r) => [r.source, r.daysLeft.badge])).toEqual([
      ['b', 'danger'],
      ['c', 'warning'],
      ['d', 'warning'],
      ['a', 'success'],
    ]);
    expect(rows[0].isCa).toBe(true);
    expect(rows[0].notAfter).toBe(T.unbekannt);
  });
});

describe('severityView and clamping edge cases', () => {
  it('maps critical, warning, info, and unknown severities', () => {
    expect(severityView('critical').badge).toBe('danger');
    expect(severityView('warning').badge).toBe('warning');
    expect(severityView('info').badge).toBe('info');
    expect(severityView('custom')).toEqual({ badge: 'info', text: 'custom' });
  });

  it('clamps usage percentages to 0..100', () => {
    const m = summaryMetrics(
      testHealth({ cpuUsageCores: 20, cpuAllocatableCores: 10, memoryUsageBytes: -1n }),
      L,
    );
    expect(m.find((x) => x.key === 'cpu')?.percent).toBe(100);
    expect(m.find((x) => x.key === 'memory')?.percent).toBe(0);
  });
});
