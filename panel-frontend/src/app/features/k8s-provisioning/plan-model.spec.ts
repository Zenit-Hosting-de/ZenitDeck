import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { ProvRunStatus } from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import {
  checkOutcome,
  compareVersions,
  groupByBatch,
  isFinalRun,
  operationText,
  parseVersion,
  planFacts,
  preflightView,
  runStatusView,
  stepKindText,
  stepStatusView,
  toRunRows,
  toSnapshotRows,
  upgradeTargets,
} from './plan-model';
import { testCheck, testPlan, testReport, testRun, testSnapshot, testStep } from './testing';

describe('plan model', () => {
  it.each([
    { status: ProvRunStatus.PLANNED, badge: 'neutral', text: 'Geplant', final: false },
    { status: ProvRunStatus.QUEUED, badge: 'neutral', text: 'Wartet', final: false },
    { status: ProvRunStatus.RUNNING, badge: 'info', text: 'Läuft', final: false },
    { status: ProvRunStatus.SUCCEEDED, badge: 'success', text: 'Erfolgreich', final: true },
    { status: ProvRunStatus.FAILED, badge: 'danger', text: 'Fehlgeschlagen', final: true },
    { status: ProvRunStatus.CANCELED, badge: 'warning', text: 'Abgebrochen', final: true },
    { status: ProvRunStatus.EXPIRED, badge: 'neutral', text: 'Abgelaufen', final: true },
    { status: ProvRunStatus.UNSPECIFIED, badge: 'neutral', text: 'Unbekannt', final: false },
  ])('run status $status', ({ status, badge, text, final }) => {
    expect(runStatusView(status)).toEqual({ badge, text });
    expect(isFinalRun(status)).toBe(final);
  });

  it.each([
    { status: '', text: 'Ausstehend' },
    { status: 'pending', text: 'Ausstehend' },
    { status: 'running', text: 'Läuft' },
    { status: 'succeeded', text: 'Erfolgreich' },
    { status: 'failed', text: 'Fehlgeschlagen' },
    { status: 'skipped', text: 'Übersprungen' },
    { status: 'weird', text: 'weird' },
  ])('step status $status', ({ status, text }) => {
    expect(stepStatusView(status).text).toBe(text);
  });

  it('names operations and step kinds', () => {
    expect(operationText('restore')).toBe('Wiederherstellung');
    expect(operationText('foo')).toBe('foo');
    expect(stepKindText({ kind: 'agent', op: 'install' })).toBe('Agent: Installation');
    expect(stepKindText({ kind: 'wait_ready', op: '' })).toBe('Warten auf Bereitschaft');
    expect(stepKindText({ kind: 'agent', op: 'new_op' })).toBe('Agent: new_op');
  });

  it('groups steps by batch in order, with targets and the current batch', () => {
    const steps = [
      testStep(2, {
        batch: 2,
        serverId: 'srv-2',
        status: 'failed',
        error: 'boom',
        tolerable: true,
      }),
      testStep(0, { batch: 1, serverId: 'srv-1', pauseAfterSeconds: 30 }),
      testStep(3, { batch: 3, kind: 'delete_node', op: '', serverId: '', nodeName: 'w-9' }),
      testStep(1, { batch: 1, serverId: 'srv-x' }),
    ];
    const batches = groupByBatch(
      steps,
      new Map([
        ['srv-1', 'cp-1'],
        ['srv-2', 'w-1'],
      ]),
      2,
    );
    expect(batches.map((b) => b.batch)).toEqual([1, 2, 3]);
    expect(batches.map((b) => b.current)).toEqual([false, true, false]);
    expect(batches[0].title).toBe('Schritt 1');
    expect(batches[0].pauseAfterSeconds).toBe(30);
    expect(batches[0].steps.map((s) => s.target)).toEqual(['cp-1', 'srv-x']);
    expect(batches[1].steps[0]).toMatchObject({ failed: true, message: 'boom', tolerable: true });
    expect(batches[2].steps[0].target).toBe('w-9');
  });

  it('summarizes plan facts', () => {
    expect(planFacts(testPlan(), 'de-DE')).toEqual({
      operation: 'Cluster aufsetzen',
      batches: 3,
      steps: 4,
      expires: expect.stringContaining('07.12.2026'),
    });
    expect(planFacts(testPlan({ batches: 0, expiresAt: undefined }), 'de-DE')).toMatchObject({
      batches: 3,
      expires: '',
    });
  });

  it.each([
    { ok: true, blocking: true, outcome: 'ok' },
    { ok: false, blocking: true, outcome: 'blocking' },
    { ok: false, blocking: false, outcome: 'warning' },
  ])('checkOutcome(ok=$ok, blocking=$blocking) = $outcome', ({ ok, blocking, outcome }) => {
    expect(checkOutcome({ ok, blocking })).toBe(outcome);
  });

  it('groups the preflight report per server, cluster-wide first', () => {
    const report = testReport([
      testCheck({ name: 'agent_online', serverId: 'srv-2', ok: false, message: 'offline' }),
      testCheck({ name: 'control_plane_count', serverId: '' }),
      testCheck({
        name: 'resources',
        serverId: 'srv-1',
        ok: false,
        blocking: false,
        message: '1 CPU',
      }),
      testCheck({ name: 'os_supported', serverId: 'srv-1' }),
    ]);
    const view = preflightView(report, new Map([['srv-1', 'cp-1']]));
    expect(view.ok).toBe(false);
    expect(view.blocking).toBe(1);
    expect(view.warnings).toBe(1);
    expect(view.groups.map((g) => g.title)).toEqual(['Cluster', 'srv-2', 'cp-1']);
    expect(view.groups[1].checks[0]).toEqual({
      name: 'agent_online',
      nameText: 'Agent verbunden',
      outcome: 'blocking',
      message: 'offline',
    });
    expect(view.groups[2]).toMatchObject({ blocking: 0, warnings: 1 });
  });

  it('treats a report without blocking failures as ok', () => {
    const view = preflightView(testReport([testCheck({ ok: false, blocking: false })]), new Map());
    expect(view.ok).toBe(true);
    expect(preflightView(testReport([]), new Map()).groups).toEqual([]);
  });

  it.each([
    { v: 'v1.31.4+k3s1', parsed: [1, 31, 4, 1] },
    { v: 'v1.30.10+rke2r2', parsed: [1, 30, 10, 2] },
    { v: '1.31.4', parsed: undefined },
  ])('parseVersion($v)', ({ v, parsed }) => {
    expect(parseVersion(v)).toEqual(parsed);
  });

  it('compares versions numerically', () => {
    expect(compareVersions('v1.30.10+k3s1', 'v1.30.9+k3s1')).toBeGreaterThan(0);
    expect(compareVersions('v1.30.9+k3s2', 'v1.30.9+k3s1')).toBeGreaterThan(0);
    expect(compareVersions('v1.30.9+k3s1', 'v1.30.9+k3s1')).toBe(0);
    expect(compareVersions('x', 'v1.30.9+k3s1')).toBeGreaterThan(0);
  });

  it('offers newer versions at most one minor ahead, newest first', () => {
    expect(
      upgradeTargets(
        ['v1.29.9+k3s1', 'v1.30.8+k3s1', 'v1.30.10+k3s1', 'v1.31.4+k3s1', 'v1.32.0+k3s1', 'bad'],
        'v1.30.8+k3s1',
      ),
    ).toEqual(['v1.31.4+k3s1', 'v1.30.10+k3s1']);
    expect(upgradeTargets(['v1.31.4+k3s1'], 'unknown')).toEqual([]);
  });

  it('builds snapshot rows, newest first', () => {
    const rows = toSnapshotRows(
      [
        testSnapshot(),
        testSnapshot({
          id: 'snap-2',
          kind: 'manual',
          storage: 's3',
          sizeBytes: 0n,
          createdBy: 'ada',
          createdAt: timestampFromDate(new Date('2026-12-07T10:00:00Z')),
        }),
      ],
      'de-DE',
    );
    expect(rows.map((r) => r.id)).toEqual(['snap-2', 'snap-1']);
    expect(rows[0]).toMatchObject({
      kindText: 'Manuell',
      storageText: 'S3',
      sizeText: '–',
      createdBy: 'ada',
    });
    expect(rows[1]).toMatchObject({
      kindText: 'Geplant',
      storageText: 'Lokal',
      sizeText: '5 MiB',
      createdBy: '–',
    });
  });

  it('builds run rows', () => {
    const rows = toRunRows(
      [testRun({ status: ProvRunStatus.FAILED, error: 'install failed' })],
      'de-DE',
    );
    expect(rows[0]).toMatchObject({
      id: 'run-1',
      operation: 'Cluster aufsetzen',
      status: { badge: 'danger', text: 'Fehlgeschlagen' },
      error: 'install failed',
      createdBy: 'ada',
    });
  });
});
