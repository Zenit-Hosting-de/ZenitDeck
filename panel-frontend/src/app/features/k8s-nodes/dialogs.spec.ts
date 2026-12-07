import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { K8sNodeService } from '../../../gen/zenitdeck/api/v1/k8snodes_pb';
import { JobState, UpdateService } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUp } from '../../shared/step-up/step-up';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { testJob } from '../updates/testing';
import { DrainDialog, parseOptionalInt } from './drain-dialog';
import { LabelsDialog } from './labels-dialog';
import { TaintsDialog } from './taints-dialog';
import { testNode } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sNodes;

interface Captured {
  drain: Record<string, unknown>[];
  labels: Record<string, unknown>[];
  taints: Record<string, unknown>[];
}

function configure(component: unknown, data: unknown, fail?: ConnectError) {
  const captured: Captured = { drain: [], labels: [], taints: [] };
  const transport = createRouterTransport((router) => {
    router.service(K8sNodeService, {
      drainNode: (req) => {
        captured.drain.push({ ...req });
        if (fail) {
          throw fail;
        }
        return { jobId: 'job-1' };
      },
      setNodeLabels: (req) => {
        captured.labels.push({ set: { ...req.set }, remove: [...req.remove] });
        if (fail) {
          throw fail;
        }
        return { node: testNode() };
      },
      setNodeTaints: (req) => {
        captured.taints.push({ taints: req.taints.map((t) => `${t.key}=${t.value}:${t.effect}`) });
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
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DIALOG_DATA, useValue: data },
      { provide: DialogRef, useValue: ref },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: { confirm: vi.fn(() => of(true)) } },
      { provide: StepUp, useValue: { run: <R>(action: () => Promise<R>) => action() } },
    ],
  });
  const fixture = TestBed.createComponent(component as never);
  const el = fixture.nativeElement as HTMLElement;
  return { fixture, el, captured, ref, toast };
}

const submitForm = (el: HTMLElement) =>
  el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));

describe('parseOptionalInt', () => {
  it.each([
    ['', -1, -1],
    [' 30 ', -1, 30],
    ['-1', 0, -1],
    ['1.5', 0, Number.NaN],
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

  it('needs the node name before it starts', async () => {
    const { el, fixture, captured } = configure(DrainDialog, data);
    await settle(fixture);
    expect(el.querySelector('[data-testid="drain-impact"]')?.textContent).toContain('4 Pods');
    expect(buttonByText(el, T.drainDialog.starten).disabled).toBe(true);
    typeInto(el.querySelector<HTMLInputElement>('#drain-confirm')!, 'node-0');
    await settle(fixture);
    expect(buttonByText(el, T.drainDialog.starten).disabled).toBe(true);
    submitForm(el);
    await settle(fixture);
    expect(captured.drain).toHaveLength(0);
  });

  it.each([
    ['grace too small', '-5', '', 0],
    ['timeout not a number', '', 'abc', 0],
    ['timeout too big', '', '99999', 0],
    ['valid defaults', '', '', 1],
    ['valid values', '30', '120', 1],
  ])('%s', async (_n, grace, timeout, drains) => {
    const { el, fixture, captured } = configure(DrainDialog, data);
    await settle(fixture);
    typeInto(el.querySelector<HTMLInputElement>('#drain-grace')!, grace);
    typeInto(el.querySelector<HTMLInputElement>('#drain-timeout')!, timeout);
    typeInto(el.querySelector<HTMLInputElement>('#drain-confirm')!, 'node-01');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(captured.drain).toHaveLength(drains);
  });

  it('sends the options and shows the job progress', async () => {
    const { el, fixture, captured, ref, toast } = configure(DrainDialog, data);
    await settle(fixture);
    el.querySelectorAll<HTMLInputElement>('input[type="checkbox"]')[0].click();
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
      force: false,
      gracePeriodSeconds: 30,
      timeoutSeconds: 300,
    });
    expect(toast.success).toHaveBeenCalledWith(T.drainDialog.gestartet('node-01'));
    expect(el.querySelector('[data-testid="job-progress"]')).not.toBeNull();
    buttonByText(el, T.drainDialog.fertig).click();
    expect(ref.close).toHaveBeenCalledWith('job-1');
  });

  it('shows a refused drain in the dialog', async () => {
    const { el, fixture } = configure(
      DrainDialog,
      data,
      new ConnectError('cluster is readonly', Code.FailedPrecondition),
    );
    await settle(fixture);
    typeInto(el.querySelector<HTMLInputElement>('#drain-confirm')!, 'node-01');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(el.textContent).toContain(T.fehler.nurLesen);
    expect(el.querySelector('[data-testid="job-progress"]')).toBeNull();
  });
});

describe('LabelsDialog', () => {
  const data = {
    clusterId: 'k1',
    nodeName: 'node-01',
    labels: { 'kubernetes.io/hostname': 'node-01', env: 'prod', team: 'a' },
  };

  it('lists protected labels read-only and saves the difference', async () => {
    const { el, fixture, captured, ref } = configure(LabelsDialog, data);
    await settle(fixture);
    expect(el.querySelector('[data-testid="protected-labels"]')?.textContent).toContain(
      'kubernetes.io/hostname',
    );
    const inputs = el.querySelectorAll<HTMLInputElement>('app-label-editor input');
    expect(inputs).toHaveLength(4);
    typeInto(inputs[1], 'staging');
    // Remove "team".
    el.querySelectorAll<HTMLButtonElement>('app-label-editor button[aria-label]')[1].click();
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(captured.labels).toEqual([{ set: { env: 'staging' }, remove: ['team'] }]);
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ name: 'node-01' }));
  });

  it.each([
    ['protected key', 'kubernetes.io/zone', 'x', T.labelsDialog.schluesselGeschuetzt],
    ['bad key', 'bad key', 'x', T.labelsDialog.schluesselFormat],
    ['bad value', 'ok', 'a b', T.labelsDialog.wertFormat],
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

  it('closes without a call when nothing changed', async () => {
    const { el, fixture, captured, ref, toast } = configure(LabelsDialog, data);
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(captured.labels).toHaveLength(0);
    expect(toast.info).toHaveBeenCalledWith(T.labelsDialog.unveraendert);
    expect(ref.close).toHaveBeenCalledWith(undefined);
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

  it('edits user taints and keeps protected ones out of the request', async () => {
    const { el, fixture, captured } = configure(TaintsDialog, data);
    await settle(fixture);
    expect(el.querySelector('[data-testid="protected-taints"]')?.textContent).toContain(
      'node.kubernetes.io/unschedulable',
    );
    expect(el.querySelectorAll('[data-testid="taint-row"]')).toHaveLength(1);
    buttonByText(el, T.taintsDialog.hinzufuegen).click();
    await settle(fixture);
    const rows = el.querySelectorAll('[data-testid="taint-row"]');
    typeInto(rows[1].querySelector<HTMLInputElement>('input')!, 'gpu');
    typeInto(rows[1].querySelector<HTMLSelectElement>('select')!, 'NoExecute');
    await settle(fixture);
    expect(el.textContent).toContain(T.taintsDialog.noExecuteWarnung);
    submitForm(el);
    await settle(fixture, 6);
    expect(captured.taints).toEqual([{ taints: ['dedicated=db:NoSchedule', 'gpu=:NoExecute'] }]);
  });

  it('rejects duplicates and empty keys', async () => {
    const { el, fixture, captured } = configure(TaintsDialog, data);
    await settle(fixture);
    buttonByText(el, T.taintsDialog.hinzufuegen).click();
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(el.textContent).toContain(T.taintsDialog.schluesselFehlt);
    const rows = el.querySelectorAll('[data-testid="taint-row"]');
    typeInto(rows[1].querySelector<HTMLInputElement>('input')!, 'dedicated');
    await settle(fixture);
    submitForm(el);
    await settle(fixture, 6);
    expect(el.textContent).toContain(T.taintsDialog.doppelt('dedicated', 'NoSchedule'));
    expect(captured.taints).toHaveLength(0);
  });
});
