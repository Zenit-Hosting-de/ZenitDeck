import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { By } from '@angular/platform-browser';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { EMPTY, of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { K8sNodeService } from '../../../gen/zenitdeck/api/v1/k8snodes_pb';
import { JobState, UpdateService } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { TEXTE } from '../../i18n/texte';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { JobProgress } from '../updates/job-progress';
import { testJob } from '../updates/testing';
import { DrainDialog, parseOptionalInt } from './drain-dialog';
import { K8sNodesApi } from './k8s-nodes-api';
import {
  DEFAULT_K8S_NODES_SETTINGS,
  K8S_NODES_SETTINGS,
  type K8sNodesSettings,
} from './k8s-nodes-settings';
import { LabelsDialog } from './labels-dialog';
import { TaintsDialog } from './taints-dialog';
import { testNode } from './testing';

const T = TEXTE.k8sNodes;

interface Captured {
  drain: Record<string, unknown>[];
  labels: Record<string, unknown>[];
  taints: Record<string, unknown>[];
}

interface ConfigureOptions {
  fail?: Error;
  failQueue?: Error[];
  settings?: K8sNodesSettings;
  stepUpResults?: (boolean | undefined | 'empty')[];
}

function configure(component: unknown, data: unknown, opts: ConfigureOptions = {}) {
  const captured: Captured = { drain: [], labels: [], taints: [] };
  const pendingErrors = [...(opts.failQueue ?? [])];
  const nextError = (): Error | undefined => pendingErrors.shift() ?? opts.fail;
  const transport = createRouterTransport((router) => {
    router.service(K8sNodeService, {
      drainNode: (req) => {
        captured.drain.push({ ...req });
        const err = nextError();
        if (err) {
          throw err;
        }
        return { jobId: 'job-1' };
      },
      setNodeLabels: (req) => {
        captured.labels.push({ set: { ...req.set }, remove: [...req.remove] });
        const err = nextError();
        if (err) {
          throw err;
        }
        return { node: testNode() };
      },
      setNodeTaints: (req) => {
        captured.taints.push({ taints: req.taints.map((t) => `${t.key}=${t.value}:${t.effect}`) });
        const err = nextError();
        if (err) {
          throw err;
        }
        return { node: testNode() };
      },
    });
    router.service(UpdateService, {
      getJob: (req) => ({
        job: testJob({ id: req.jobId, kind: 'k8s.node_drain', state: JobState.RUNNING }),
      }),
      async *watchJob(_req, ctx) {
        await new Promise((resolve) => ctx.signal.addEventListener('abort', resolve));
        yield* [];
      },
    });
  });
  const ref = { close: vi.fn() };
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() };
  const stepUpQueue = [...(opts.stepUpResults ?? [true])];
  const dialog = {
    confirm: vi.fn(() => of(true)),
    open: vi.fn(() => {
      const next = stepUpQueue.shift();
      return { closed: next === 'empty' ? EMPTY : of(next) };
    }),
  };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DIALOG_DATA, useValue: data },
      { provide: DialogRef, useValue: ref },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
      { provide: K8S_NODES_SETTINGS, useValue: opts.settings ?? DEFAULT_K8S_NODES_SETTINGS },
    ],
  });
  const fixture = TestBed.createComponent(component as never);
  const el = fixture.nativeElement as HTMLElement;
  return { fixture, el, captured, ref, toast, dialog };
}

const submitForm = (el: HTMLElement) =>
  el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));

describe('parseOptionalInt', () => {
  it.each([
    ['', -1, -1],
    ['   ', 60, 60],
    ['0', -1, 0],
    [' 30 ', -1, 30],
    ['-1', 0, -1],
    ['1.5', 0, Number.NaN],
    ['12abc', 0, Number.NaN],
    ['+5', 0, Number.NaN],
    ['1e2', 0, Number.NaN],
    ['abc', 0, Number.NaN],
  ])('"%s" (fallback %s) → %s', (text, fallback, expected) => {
    expect(parseOptionalInt(text, fallback)).toBe(expected);
  });
});

describe('DrainDialog', () => {
  const data = {
    clusterId: 'k1',
    nodeName: 'node-01',
    impact: { pods: 4, emptyDir: 1, unmanaged: 2 },
  };

  it('needs the exact node name before it starts', async () => {
    const { el, fixture, captured } = configure(DrainDialog, data);
    await settle(fixture);
    expect(el.querySelector('[data-testid="drain-impact"]')?.textContent).toContain('4 Pods');
    expect(buttonByText(el, T.drainDialog.starten).disabled).toBe(true);
    typeInto(el.querySelector<HTMLInputElement>('#drain-confirm')!, 'node-0');
    await settle(fixture);
    expect(buttonByText(el, T.drainDialog.starten).disabled).toBe(true);
    typeInto(el.querySelector<HTMLInputElement>('#drain-confirm')!, ' node-01 ');
    await settle(fixture);
    expect(buttonByText(el, T.drainDialog.starten).disabled).toBe(true);
    submitForm(el);
    await settle(fixture);
    expect(captured.drain).toHaveLength(0);
    expect(el.textContent).toContain(T.drainDialog.bestaetigenFalsch);
  });

  it('omits impact summary when no impact data is passed', async () => {
    const { el, fixture } = configure(DrainDialog, { clusterId: 'k1', nodeName: 'node-01' });
    await settle(fixture);
    expect(el.querySelector('[data-testid="drain-impact"]')).toBeNull();
  });

  it('pre-populates defaults from K8S_NODES_SETTINGS', async () => {
    const settings: K8sNodesSettings = {
      ...DEFAULT_K8S_NODES_SETTINGS,
      drain: {
        ...DEFAULT_K8S_NODES_SETTINGS.drain,
        defaultDeleteEmptyDirData: true,
        defaultForce: true,
        defaultTimeoutSeconds: 120,
      },
    };
    const { el, fixture, captured } = configure(DrainDialog, data, { settings });
    await settle(fixture);
    const checkboxes = el.querySelectorAll<HTMLInputElement>('input[type="checkbox"]');
    expect(checkboxes[0].checked).toBe(true);
    expect(checkboxes[1].checked).toBe(true);
    expect(el.querySelector<HTMLInputElement>('#drain-timeout')!.value).toBe('120');
    typeInto(el.querySelector<HTMLInputElement>('#drain-confirm')!, 'node-01');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 8);
    expect(captured.drain[0]).toMatchObject({
      deleteEmptydirData: true,
      force: true,
      timeoutSeconds: 120,
      gracePeriodSeconds: -1,
    });
  });

  it.each([
    ['grace too small', '-5', '', 0, T.drainDialog.gnadenfristFormat(-1, 3600)],
    ['grace too big', '3601', '', 0, T.drainDialog.gnadenfristFormat(-1, 3600)],
    ['grace decimal', '1.5', '', 0, T.drainDialog.gnadenfristFormat(-1, 3600)],
    ['timeout negative', '', '-1', 0, T.drainDialog.zeitlimitFormat(0, 3600)],
    ['timeout not a number', '', 'abc', 0, T.drainDialog.zeitlimitFormat(0, 3600)],
    ['timeout too big', '', '99999', 0, T.drainDialog.zeitlimitFormat(0, 3600)],
    ['valid defaults', '', '', 1, ''],
    ['valid boundary mins', '-1', '0', 1, ''],
    ['valid boundary zero grace', '0', '0', 1, ''],
    ['valid boundary maxes', '3600', '3600', 1, ''],
    ['valid values', '30', '120', 1, ''],
  ])('%s', async (_n, grace, timeout, drains, errorText) => {
    const { el, fixture, captured } = configure(DrainDialog, data);
    await settle(fixture);
    typeInto(el.querySelector<HTMLInputElement>('#drain-grace')!, grace);
    typeInto(el.querySelector<HTMLInputElement>('#drain-timeout')!, timeout);
    typeInto(el.querySelector<HTMLInputElement>('#drain-confirm')!, 'node-01');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(captured.drain).toHaveLength(drains);
    if (errorText) {
      expect(el.textContent).toContain(errorText);
    }
  });

  it('sends both checkboxes and options, shows job progress and closes with job id', async () => {
    const { el, fixture, captured, ref, toast } = configure(DrainDialog, data);
    await settle(fixture);
    const checkboxes = el.querySelectorAll<HTMLInputElement>('input[type="checkbox"]');
    checkboxes[0].click();
    checkboxes[1].click();
    typeInto(el.querySelector<HTMLInputElement>('#drain-grace')!, '30');
    typeInto(el.querySelector<HTMLInputElement>('#drain-timeout')!, '300');
    typeInto(el.querySelector<HTMLInputElement>('#drain-confirm')!, 'node-01');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 8);
    expect(captured.drain[0]).toMatchObject({
      clusterId: 'k1',
      name: 'node-01',
      confirmName: 'node-01',
      deleteEmptydirData: true,
      force: true,
      gracePeriodSeconds: 30,
      timeoutSeconds: 300,
    });
    expect(toast.success).toHaveBeenCalledWith(T.drainDialog.gestartet('node-01'));
    expect(el.querySelector('[data-testid="job-progress"]')).not.toBeNull();
    buttonByText(el, T.drainDialog.fertig).click();
    expect(ref.close).toHaveBeenCalledWith('job-1');
  });

  it('closes with job id when JobProgress emits closed', async () => {
    const { el, fixture, ref } = configure(DrainDialog, data);
    await settle(fixture);
    typeInto(el.querySelector<HTMLInputElement>('#drain-confirm')!, 'node-01');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 8);
    fixture.debugElement.query(By.directive(JobProgress)).triggerEventHandler('closed', undefined);
    expect(ref.close).toHaveBeenCalledWith('job-1');
  });

  it('cancels without calling drain', async () => {
    const { el, fixture, captured, ref } = configure(DrainDialog, data);
    await settle(fixture);
    buttonByText(el, T.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith(undefined);
    expect(captured.drain).toHaveLength(0);
  });

  it('retries drain once after a StepUp MFA challenge succeeds', async () => {
    const { el, fixture, captured, dialog, toast } = configure(DrainDialog, data, {
      failQueue: [new ConnectError('fresh second factor required: drain', Code.PermissionDenied)],
      stepUpResults: [true],
    });
    await settle(fixture);
    el.querySelectorAll<HTMLInputElement>('input[type="checkbox"]')[1].click();
    typeInto(el.querySelector<HTMLInputElement>('#drain-grace')!, '45');
    typeInto(el.querySelector<HTMLInputElement>('#drain-confirm')!, 'node-01');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 8);
    expect(dialog.open).toHaveBeenCalledTimes(1);
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(captured.drain).toHaveLength(2);
    expect(captured.drain[1]).toEqual(captured.drain[0]);
    expect(toast.success).toHaveBeenCalledWith(T.drainDialog.gestartet('node-01'));
    expect(toast.error).not.toHaveBeenCalled();
    expect(el.querySelector('[data-testid="job-progress"]')).not.toBeNull();
  });

  it.each([false, undefined, 'empty'] as const)(
    'suppresses error alert and toast when StepUp is canceled (%s)',
    async (stepUpOutcome) => {
      const { el, fixture, captured, dialog, toast } = configure(DrainDialog, data, {
        failQueue: [
          new ConnectError('require a fresh second factor', Code.PermissionDenied),
        ],
        stepUpResults: [stepUpOutcome],
      });
      await settle(fixture);
      typeInto(el.querySelector<HTMLInputElement>('#drain-confirm')!, 'node-01');
      await settle(fixture);
      submitForm(el);
      await settle(fixture, 8);
      expect(dialog.open).toHaveBeenCalledTimes(1);
      expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
      expect(captured.drain).toHaveLength(1);
      expect(toast.error).not.toHaveBeenCalled();
      expect(toast.success).not.toHaveBeenCalled();
      expect(el.querySelector('z-alert[status="danger"]')).toBeNull();
      expect(el.querySelector('[data-testid="job-progress"]')).toBeNull();
      expect(buttonByText(el, T.drainDialog.starten).disabled).toBe(false);
    },
  );

  it('shows the retry error without re-opening StepUp when the retried drain fails', async () => {
    const { el, fixture, captured, dialog, toast } = configure(DrainDialog, data, {
      failQueue: [
        new ConnectError('fresh second factor required', Code.PermissionDenied),
        new ConnectError('version conflict', Code.Aborted),
      ],
      stepUpResults: [true],
    });
    await settle(fixture);
    typeInto(el.querySelector<HTMLInputElement>('#drain-confirm')!, 'node-01');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 8);
    expect(dialog.open).toHaveBeenCalledTimes(1);
    expect(captured.drain).toHaveLength(2);
    expect(el.textContent).toContain(T.fehler.konflikt);
    expect(el.textContent).toContain('version conflict');
    expect(toast.success).not.toHaveBeenCalled();
    expect(el.querySelector('[data-testid="job-progress"]')).toBeNull();
  });

  it('does not open StepUp for a non-MFA PermissionDenied error', async () => {
    const { el, fixture, dialog } = configure(DrainDialog, data, {
      fail: new ConnectError('cluster access denied', Code.PermissionDenied),
    });
    await settle(fixture);
    typeInto(el.querySelector<HTMLInputElement>('#drain-confirm')!, 'node-01');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(dialog.open).not.toHaveBeenCalled();
    expect(el.textContent).toContain(T.fehler.keineBerechtigung);
  });

  it('shows a refused drain with detail and clears the error on successful retry', async () => {
    const { el, fixture, toast } = configure(DrainDialog, data, {
      failQueue: [new ConnectError('cluster is readonly', Code.FailedPrecondition)],
    });
    await settle(fixture);
    typeInto(el.querySelector<HTMLInputElement>('#drain-confirm')!, 'node-01');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(el.textContent).toContain(T.fehler.nurLesen);
    expect(el.textContent).toContain('cluster is readonly');
    expect(el.querySelector('[data-testid="job-progress"]')).toBeNull();

    submitForm(el);
    await settle(fixture, 8);
    expect(el.querySelector('z-alert[status="danger"]')).toBeNull();
    expect(el.querySelector('[data-testid="job-progress"]')).not.toBeNull();
    expect(toast.success).toHaveBeenCalledWith(T.drainDialog.gestartet('node-01'));
  });

  it('omits the detail span for a network error', async () => {
    const { el, fixture } = configure(DrainDialog, data);
    vi.spyOn(TestBed.inject(K8sNodesApi), 'drain').mockRejectedValue(
      new TypeError('Failed to fetch'),
    );
    await settle(fixture);
    typeInto(el.querySelector<HTMLInputElement>('#drain-confirm')!, 'node-01');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    const alert = el.querySelector('z-alert[status="danger"]');
    expect(alert?.textContent).toContain(TEXTE.fehler.netzwerk);
    expect(alert?.querySelector('span.mono-sm')).toBeNull();
  });
});

describe('LabelsDialog', () => {
  const data = {
    clusterId: 'k1',
    nodeName: 'node-01',
    labels: {
      'kubernetes.io/hostname': 'node-01',
      'node-role.kubernetes.io/worker': '',
      env: 'prod',
      team: 'a',
    },
  };

  it('lists protected labels read-only, keeps role prefix editable and saves the difference', async () => {
    const { el, fixture, captured, ref, toast } = configure(LabelsDialog, data);
    await settle(fixture);
    const protectedEl = el.querySelector('[data-testid="protected-labels"]');
    expect(protectedEl?.textContent).toContain('kubernetes.io/hostname');
    expect(protectedEl?.textContent).not.toContain('node-role.kubernetes.io/worker');
    const inputs = el.querySelectorAll<HTMLInputElement>('app-label-editor input');
    // 3 editable rows (env, node-role.kubernetes.io/worker, team) -> 6 inputs.
    expect(inputs).toHaveLength(6);
    typeInto(inputs[1], 'staging');
    // Remove "team" (third editable row, alphabetical).
    el.querySelectorAll<HTMLButtonElement>('app-label-editor button[aria-label]')[2].click();
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(captured.labels).toEqual([{ set: { env: 'staging' }, remove: ['team'] }]);
    expect(toast.success).toHaveBeenCalledWith(T.labelsDialog.gespeichert('node-01'));
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ name: 'node-01' }));
  });

  it('hides the protected labels section when there are none', async () => {
    const { el, fixture } = configure(LabelsDialog, { ...data, labels: { env: 'prod' } });
    await settle(fixture);
    expect(el.querySelector('[data-testid="protected-labels"]')).toBeNull();
  });

  it('adds a new label with an empty value', async () => {
    const { el, fixture, captured } = configure(LabelsDialog, { ...data, labels: {} });
    await settle(fixture);
    buttonByText(el, 'Label hinzufügen').click();
    await settle(fixture);
    const inputs = el.querySelectorAll<HTMLInputElement>('app-label-editor input');
    typeInto(inputs[0], 'rack');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(captured.labels).toEqual([{ set: { rack: '' }, remove: [] }]);
  });

  it.each([
    ['protected key', 'kubernetes.io/zone', 'x', T.labelsDialog.schluesselGeschuetzt],
    ['bad key', 'bad key', 'x', T.labelsDialog.schluesselFormat],
    ['bad value', 'ok', 'a b', T.labelsDialog.wertFormat],
    ['empty key', '', 'x', TEXTE.labels.schluesselFehlt],
  ])('rejects a %s', async (_n, key, value, message) => {
    const { el, fixture, captured } = configure(LabelsDialog, { ...data, labels: {} });
    await settle(fixture);
    buttonByText(el, 'Label hinzufügen').click();
    await settle(fixture);
    const inputs = el.querySelectorAll<HTMLInputElement>('app-label-editor input');
    typeInto(inputs[0], key);
    typeInto(inputs[1], value);
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(captured.labels).toHaveLength(0);
    expect(el.textContent).toContain(message);
  });

  it('rejects duplicate label keys', async () => {
    const { el, fixture, captured } = configure(LabelsDialog, { ...data, labels: { env: 'prod' } });
    await settle(fixture);
    buttonByText(el, 'Label hinzufügen').click();
    await settle(fixture);
    const inputs = el.querySelectorAll<HTMLInputElement>('app-label-editor input');
    typeInto(inputs[2], 'env');
    typeInto(inputs[3], 'dev');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(captured.labels).toHaveLength(0);
    expect(el.textContent).toContain(T.labelsDialog.doppelt('env'));
  });

  it('rejects more labels than maxEntries allows', async () => {
    const settings: K8sNodesSettings = {
      ...DEFAULT_K8S_NODES_SETTINGS,
      labels: { ...DEFAULT_K8S_NODES_SETTINGS.labels, maxEntries: 1 },
    };
    const { el, fixture, captured } = configure(
      LabelsDialog,
      { ...data, labels: { a: '1', b: '2' } },
      { settings },
    );
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(captured.labels).toHaveLength(0);
    expect(el.textContent).toContain(T.labelsDialog.zuViele(1));
  });

  it('shows an error alert on save failure and allows retry', async () => {
    const { el, fixture, ref, toast } = configure(
      LabelsDialog,
      { ...data, labels: { env: 'prod' } },
      { failQueue: [new ConnectError('cluster is readonly', Code.FailedPrecondition)] },
    );
    await settle(fixture);
    const inputs = el.querySelectorAll<HTMLInputElement>('app-label-editor input');
    typeInto(inputs[1], 'staging');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(el.textContent).toContain(T.fehler.nurLesen);
    expect(el.textContent).toContain('cluster is readonly');
    expect(ref.close).not.toHaveBeenCalled();

    submitForm(el);
    await settle(fixture, 6);
    expect(toast.success).toHaveBeenCalledWith(T.labelsDialog.gespeichert('node-01'));
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ name: 'node-01' }));
  });

  it('closes without a call when canceled or nothing changed', async () => {
    const { el, fixture, captured, ref, toast } = configure(LabelsDialog, data);
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(captured.labels).toHaveLength(0);
    expect(toast.info).toHaveBeenCalledWith(T.labelsDialog.unveraendert);
    expect(ref.close).toHaveBeenCalledWith(undefined);

    ref.close.mockClear();
    buttonByText(el, T.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith(undefined);
    expect(captured.labels).toHaveLength(0);
  });
});

describe('TaintsDialog', () => {
  const data = {
    clusterId: 'k1',
    nodeName: 'node-01',
    taints: testNode({
      taints: [
        { key: 'node.kubernetes.io/unschedulable', effect: 'NoSchedule', protected: true },
        { key: 'dedicated', value: 'db', effect: 'NoSchedule' },
      ],
    }).taints,
  };

  it('edits user taints, trims inputs and keeps protected ones out of the request', async () => {
    const { el, fixture, captured, ref, toast } = configure(TaintsDialog, data);
    await settle(fixture);
    expect(el.querySelector('[data-testid="protected-taints"]')?.textContent).toContain(
      'node.kubernetes.io/unschedulable',
    );
    expect(el.textContent).not.toContain(T.taintsDialog.noExecuteWarnung);
    expect(el.querySelectorAll('[data-testid="taint-row"]')).toHaveLength(1);
    buttonByText(el, T.taintsDialog.hinzufuegen).click();
    await settle(fixture);
    const rows = el.querySelectorAll('[data-testid="taint-row"]');
    const newInputs = rows[1].querySelectorAll<HTMLInputElement>('input');
    typeInto(newInputs[0], ' gpu ');
    typeInto(newInputs[1], ' nvidia ');
    typeInto(rows[1].querySelector<HTMLSelectElement>('select')!, 'NoExecute');
    await settle(fixture);
    expect(el.textContent).toContain(T.taintsDialog.noExecuteWarnung);
    submitForm(el);
    await settle(fixture, 6);
    expect(captured.taints).toEqual([
      { taints: ['dedicated=db:NoSchedule', 'gpu=nvidia:NoExecute'] },
    ]);
    expect(toast.success).toHaveBeenCalledWith(T.taintsDialog.gespeichert('node-01'));
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ name: 'node-01' }));
  });

  it('hides protected taints section when there are none and allows same key with different effect', async () => {
    const { el, fixture, captured } = configure(TaintsDialog, {
      ...data,
      taints: testNode({ taints: [{ key: 'dedicated', value: 'db', effect: 'NoSchedule' }] })
        .taints,
    });
    await settle(fixture);
    expect(el.querySelector('[data-testid="protected-taints"]')).toBeNull();
    buttonByText(el, T.taintsDialog.hinzufuegen).click();
    await settle(fixture);
    const rows = el.querySelectorAll('[data-testid="taint-row"]');
    typeInto(rows[1].querySelector<HTMLInputElement>('input')!, 'dedicated');
    typeInto(rows[1].querySelector<HTMLSelectElement>('select')!, 'PreferNoSchedule');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(captured.taints).toEqual([
      { taints: ['dedicated=db:NoSchedule', 'dedicated=:PreferNoSchedule'] },
    ]);
  });

  it('removes rows, clears NoExecute warning and saves an empty list', async () => {
    const { el, fixture, captured } = configure(TaintsDialog, {
      ...data,
      taints: testNode({ taints: [{ key: 'drain', value: '', effect: 'NoExecute' }] }).taints,
    });
    await settle(fixture);
    expect(el.textContent).toContain(T.taintsDialog.noExecuteWarnung);
    el.querySelector<HTMLButtonElement>('[data-testid="taint-row"] button')!.click();
    await settle(fixture);
    expect(el.querySelectorAll('[data-testid="taint-row"]')).toHaveLength(0);
    expect(el.textContent).toContain(T.taintsDialog.keine);
    expect(el.textContent).not.toContain(T.taintsDialog.noExecuteWarnung);
    submitForm(el);
    await settle(fixture, 6);
    expect(captured.taints).toEqual([{ taints: [] }]);
  });

  it('rejects duplicates, empty keys, bad key formats and bad value formats', async () => {
    const { el, fixture, captured } = configure(TaintsDialog, data);
    await settle(fixture);
    buttonByText(el, T.taintsDialog.hinzufuegen).click();
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(el.textContent).toContain(T.taintsDialog.schluesselFehlt);

    const rows = el.querySelectorAll('[data-testid="taint-row"]');
    const inputs = rows[1].querySelectorAll<HTMLInputElement>('input');
    typeInto(inputs[0], 'bad key');
    typeInto(inputs[1], '-bad');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(el.textContent).toContain(T.taintsDialog.schluesselFormat);
    expect(el.textContent).toContain(T.taintsDialog.wertFormat);

    typeInto(inputs[0], 'dedicated');
    typeInto(inputs[1], 'ok');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(el.textContent).toContain(T.taintsDialog.doppelt('dedicated', 'NoSchedule'));
    expect(captured.taints).toHaveLength(0);
  });

  it('rejects more taints than maxEntries allows', async () => {
    const settings: K8sNodesSettings = {
      ...DEFAULT_K8S_NODES_SETTINGS,
      taints: { ...DEFAULT_K8S_NODES_SETTINGS.taints, maxEntries: 1 },
    };
    const { el, fixture, captured } = configure(TaintsDialog, data, { settings });
    await settle(fixture);
    buttonByText(el, T.taintsDialog.hinzufuegen).click();
    await settle(fixture);
    const rows = el.querySelectorAll('[data-testid="taint-row"]');
    typeInto(rows[1].querySelector<HTMLInputElement>('input')!, 'gpu');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(captured.taints).toHaveLength(0);
    expect(el.textContent).toContain(T.taintsDialog.zuViele(1));
  });

  it('shows an error alert on save failure and allows retry', async () => {
    const { el, fixture, ref, toast } = configure(TaintsDialog, data, {
      failQueue: [new ConnectError('conflict', Code.Aborted)],
    });
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(el.textContent).toContain(T.fehler.konflikt);
    expect(el.textContent).toContain('conflict');
    expect(ref.close).not.toHaveBeenCalled();

    submitForm(el);
    await settle(fixture, 6);
    expect(toast.success).toHaveBeenCalledWith(T.taintsDialog.gespeichert('node-01'));
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ name: 'node-01' }));
  });

  it('closes without saving when canceled', async () => {
    const { el, fixture, captured, ref } = configure(TaintsDialog, data);
    await settle(fixture);
    buttonByText(el, T.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith(undefined);
    expect(captured.taints).toHaveLength(0);
  });
});
