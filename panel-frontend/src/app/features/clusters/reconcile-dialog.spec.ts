import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog } from 'zenit-ui';
import {
  LogicalClusterService,
  RolloutSchema,
  type ReconcileRequest,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { TEXTE } from '../../i18n/texte';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { DEFAULT_ROLLOUTS_SETTINGS, ROLLOUTS_SETTINGS } from '../rollouts/rollouts-settings';
import { ReconcileDialog, type ReconcileDialogData } from './reconcile-dialog';
import { buttonByText, label, settle, typeInto } from './spec-helpers';
import { testItem } from './testing';

const A = TEXTE.cluster.angleichenDialog;
const ITEMS = [
  testItem({ id: 'i1', name: 'kernel', kind: 'sysctl' }),
  testItem({ id: 'i2', name: 'zeit', kind: 'ntp' }),
];

async function setup(
  opts: {
    data?: Partial<ReconcileDialogData>;
    stepUpResult?: boolean | undefined;
    reconcile?: (req: ReconcileRequest, call: number) => Promise<{ rollout: ReturnType<typeof create<typeof RolloutSchema>> }> | { rollout: ReturnType<typeof create<typeof RolloutSchema>> };
  } = {},
) {
  const requests: ReconcileRequest[] = [];
  let call = 0;
  const transport = createRouterTransport((router) =>
    router.service(LogicalClusterService, {
      reconcile: async (req) => {
        call++;
        requests.push(req);
        if (opts.reconcile) {
          return opts.reconcile(req, call);
        }
        return { rollout: create(RolloutSchema, { id: 'roll-1' }) };
      },
    }),
  );
  const ref = { close: vi.fn() };
  const dialog = { open: vi.fn(() => ({ closed: of(opts.stepUpResult) })) };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DialogRef, useValue: ref },
      { provide: ZDialog, useValue: dialog },
      {
        provide: DIALOG_DATA,
        useValue: {
          clusterId: 'c1',
          clusterName: 'web',
          items: ITEMS,
          hasDrift: true,
          ...opts.data,
        } satisfies ReconcileDialogData,
      },
      { provide: ROLLOUTS_SETTINGS, useValue: DEFAULT_ROLLOUTS_SETTINGS },
    ],
  });
  const fixture = TestBed.createComponent(ReconcileDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const checkboxByText = (text: string) =>
    [...el.querySelectorAll('z-checkbox')].find((c) => label(c).includes(text))!.querySelector<HTMLInputElement>(
      'input[type="checkbox"]',
    )!;
  const submitForm = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
  };
  return { fixture, el, requests, ref, dialog, checkboxByText, submitForm };
}

describe('ReconcileDialog', () => {
  it('preselects onlyDrifted based on hasDrift and starts reconcile for all items', async () => {
    const { el, fixture, requests, ref, checkboxByText, submitForm } = await setup({
      data: { hasDrift: true },
    });
    expect(el.textContent).toContain(A.titel('web'));
    expect(checkboxByText(A.alleElemente).checked).toBe(true);
    expect(checkboxByText(A.nurAbweichende).checked).toBe(true);
    expect(checkboxByText(A.wartungEinbeziehen).checked).toBe(false);

    checkboxByText(A.wartungEinbeziehen).click();
    await settle(fixture);
    await submitForm();

    expect(requests).toHaveLength(1);
    expect(requests[0]).toMatchObject({
      clusterId: 'c1',
      itemIds: [],
      serverIds: [],
      onlyDrifted: true,
      includeMaintenance: true,
    });
    expect(requests[0].strategy?.batchSize).toBe(DEFAULT_ROLLOUTS_SETTINGS.strategy.defaults.batchSize);
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ id: 'roll-1' }));
  });

  it('defaults onlyDrifted to false when hasDrift is false', async () => {
    const { checkboxByText, requests, submitForm } = await setup({ data: { hasDrift: false } });
    expect(checkboxByText(A.nurAbweichende).checked).toBe(false);
    await submitForm();
    expect(requests[0].onlyDrifted).toBe(false);
  });

  it('requires at least one item when allItems is unchecked and sends selected ids', async () => {
    const { el, fixture, requests, checkboxByText, submitForm } = await setup();
    checkboxByText(A.alleElemente).click();
    await settle(fixture);
    await submitForm();
    expect(requests).toHaveLength(0);
    expect(el.querySelector('[role="alert"]')?.textContent?.trim()).toBe(A.keineElemente);

    checkboxByText('kernel').click();
    checkboxByText('zeit').click();
    await settle(fixture);
    expect(el.querySelector('[role="alert"]')).toBeNull();
    checkboxByText('zeit').click();
    await settle(fixture);
    await submitForm();

    expect(requests).toHaveLength(1);
    expect(requests[0].itemIds).toEqual(['i1']);

    checkboxByText(A.alleElemente).click();
    await settle(fixture);
    await submitForm();
    expect(requests[1].itemIds).toEqual([]);
  });

  it('blocks submit when the rollout strategy is invalid', async () => {
    const { el, requests, ref, submitForm } = await setup();
    const batchInput = el.querySelector<HTMLInputElement>('input[id$="-batch"]')!;
    typeInto(batchInput, '-1');
    await submitForm();
    expect(requests).toHaveLength(0);
    expect(ref.close).not.toHaveBeenCalled();
  });

  it('challenges StepUp MFA and retries reconcile once when verified', async () => {
    const { el, requests, ref, dialog, submitForm } = await setup({
      stepUpResult: true,
      reconcile: (_req, call) => {
        if (call === 1) {
          throw new ConnectError('fresh second factor required: reconcile', Code.PermissionDenied);
        }
        return { rollout: create(RolloutSchema, { id: 'roll-after-mfa' }) };
      },
    });
    await submitForm();
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(requests).toHaveLength(2);
    expect(el.querySelector('z-alert')).toBeNull();
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ id: 'roll-after-mfa' }));
  });

  it('suppresses StepUpCanceledError without showing an error alert', async () => {
    const { el, requests, ref, dialog, submitForm } = await setup({
      stepUpResult: undefined,
      reconcile: () => {
        throw new ConnectError('fresh second factor required: reconcile', Code.PermissionDenied);
      },
    });
    await submitForm();
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(requests).toHaveLength(1);
    expect(el.querySelector('z-alert')).toBeNull();
    expect(ref.close).not.toHaveBeenCalled();
  });

  it('shows an error alert for non-MFA errors and errors on retry after StepUp', async () => {
    const { el, requests, ref, submitForm } = await setup({
      stepUpResult: true,
      reconcile: (_req, call) => {
        if (call === 1) {
          throw new ConnectError('fresh second factor required: reconcile', Code.PermissionDenied);
        }
        throw new ConnectError('cluster busy', Code.FailedPrecondition);
      },
    });
    await submitForm();
    expect(requests).toHaveLength(2);
    expect(el.textContent).toContain(TEXTE.cluster.drift.aktionFehlerTitel);
    expect(el.textContent).toContain('cluster busy');
    expect(ref.close).not.toHaveBeenCalled();
  });

  it('ignores duplicate submits while saving and closes on cancel', async () => {
    let resolveCall!: (value: { rollout: ReturnType<typeof create<typeof RolloutSchema>> }) => void;
    const { el, fixture, requests, ref } = await setup({
      reconcile: () =>
        new Promise((resolve) => {
          resolveCall = resolve;
        }),
    });
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
    expect(requests).toHaveLength(1);

    resolveCall({ rollout: create(RolloutSchema, { id: 'roll-1' }) });
    await settle(fixture);
    expect(ref.close).toHaveBeenCalledTimes(1);

    buttonByText(el, A.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith();
  });
});
