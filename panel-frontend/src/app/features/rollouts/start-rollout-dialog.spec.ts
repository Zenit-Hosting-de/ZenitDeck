import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog } from 'zenit-ui';
import { create } from '@bufbuild/protobuf';
import {
  RolloutBatchSchema,
  RolloutService,
  RolloutStepStatus,
  type RolloutBatch,
  type RolloutStep,
  type StartRolloutRequest,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { InstallMode, RebootPolicy } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { buttonByText, label, settle, typeInto } from '../clusters/spec-helpers';
import { DEFAULT_ROLLOUTS_SETTINGS, ROLLOUTS_SETTINGS } from './rollouts-settings';
import { StartRolloutDialog, type StartRolloutDialogData } from './start-rollout-dialog';
import { testRollout, testStep } from './testing';
import { TEXTE } from '../../i18n/texte';

const S = TEXTE.rollouts.start;

const batch = (index: number, steps: RolloutStep[]): RolloutBatch =>
  create(RolloutBatchSchema, { index, steps });

const CLUSTER_DATA: StartRolloutDialogData = {
  cluster: { id: 'c1', name: 'web', roles: ['db', 'web'] },
  servers: [
    { id: 'srv-1', name: 'web-01' },
    { id: 'srv-2', name: 'web-02' },
  ],
  canReboot: true,
};

interface SetupOptions {
  /** The real start asks for a fresh second factor (panel message) until the TOTP dialog was confirmed. */
  freshMfa?: boolean;
  /** Every StartRollout call fails with this error. */
  fail?: ConnectError;
}

async function setup(data: StartRolloutDialogData = CLUSTER_DATA, options: SetupOptions = {}) {
  const requests: StartRolloutRequest[] = [];
  let verified = !options.freshMfa;
  const stepUps: number[] = [];
  const transport = createRouterTransport((router) => {
    router.service(RolloutService, {
      startRollout: (req) => {
        requests.push(req);
        if (options.fail) {
          throw options.fail;
        }
        if (req.dryRun) {
          return {
            rollout: testRollout({
              id: '',
              batches: [
                batch(0, [
                  testStep({ serverName: 'web-01', status: RolloutStepStatus.PENDING }),
                  testStep({
                    index: 1,
                    serverName: 'web-02',
                    status: RolloutStepStatus.SKIPPED,
                    message: 'in maintenance',
                  }),
                ]),
              ],
            }),
          };
        }
        if (!verified) {
          throw new ConnectError(
            'rollouts that may reboot servers require a fresh second factor',
            Code.PermissionDenied,
          );
        }
        return { rollout: testRollout({ id: 'ro-9', name: req.name }) };
      },
    });
  });
  const dialog = {
    open: () => {
      stepUps.push(1);
      verified = true;
      return { closed: of(true) };
    },
  };
  const ref = { close: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: data },
      { provide: ZDialog, useValue: dialog },
      { provide: ROLLOUTS_SETTINGS, useValue: DEFAULT_ROLLOUTS_SETTINGS },
    ],
  });
  const fixture = TestBed.createComponent(StartRolloutDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const choose = async (text: string) => {
    const option = [...el.querySelectorAll('label')].find((l) => label(l).startsWith(text));
    if (!option) {
      throw new Error(`no option "${text}"`);
    }
    option.querySelector<HTMLInputElement>('input')!.click();
    await settle(fixture);
  };
  const check = async (text: string) => {
    const box = [...el.querySelectorAll('z-checkbox')].find((c) => label(c) === text);
    if (!box) {
      throw new Error(`no checkbox "${text}"`);
    }
    box.querySelector<HTMLInputElement>('input')!.click();
    await settle(fixture);
  };
  const preview = async () => {
    buttonByText(el, S.planAnzeigen).click();
    await settle(fixture, 8);
  };
  const start = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture, 8);
  };
  return { fixture, el, requests, ref, stepUps, choose, check, preview, start };
}

describe('StartRolloutDialog', () => {
  it('shows the dry-run plan with batches and skipped servers', async () => {
    const { el, requests, preview, ref } = await setup();
    await preview();
    expect(requests).toHaveLength(1);
    expect(requests[0].dryRun).toBe(true);
    expect(requests[0].target?.target).toEqual(
      expect.objectContaining({
        case: 'cluster',
        value: expect.objectContaining({ clusterId: 'c1', roles: [] }),
      }),
    );
    const summary = el.querySelector('[data-testid="start-rollout-plan-summary"]')!;
    expect(label(summary)).toBe(S.planZusammenfassung(1, 1, 1));
    const batches = [...el.querySelectorAll('[data-testid="start-rollout-plan-batch"]')].map(label);
    expect(batches).toEqual([`${S.planBatch(1)}: web-01`]);
    const skipped = el.querySelector('[data-testid="start-rollout-plan-skipped"]')!;
    expect(label(skipped)).toContain('in maintenance');
    expect(ref.close).not.toHaveBeenCalled();
  });

  it('marks the plan as stale after a change', async () => {
    const { el, preview, check } = await setup();
    await preview();
    expect(el.textContent).not.toContain(S.planVeraltet);
    await check('web');
    expect(el.textContent).toContain(S.planVeraltet);
  });

  it('starts the same request for real and closes with the rollout', async () => {
    const { el, requests, ref, choose, check, preview, start } = await setup();
    await choose(S.umfangSicherheit);
    await check('web');
    await check(S.wartung);
    typeInto(el.querySelector<HTMLInputElement>('input[id$="-name"]')!, 'Patchday');
    await preview();
    await start();
    expect(requests).toHaveLength(2);
    const [plan, real] = requests;
    expect(real.dryRun).toBe(false);
    expect({ ...real, dryRun: true }).toEqual(plan);
    expect(real.name).toBe('Patchday');
    expect(real.includeMaintenance).toBe(true);
    expect(real.target?.target.case).toBe('cluster');
    expect(real.target?.target.value).toEqual(expect.objectContaining({ roles: ['web'] }));
    const action = real.action?.action;
    expect(action?.case).toBe('installUpdates');
    expect(action?.value).toEqual(
      expect.objectContaining({ mode: InstallMode.SECURITY, rebootPolicy: RebootPolicy.NEVER }),
    );
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ id: 'ro-9' }));
  });

  it('asks for a fresh second factor before a reboot rollout and repeats the start', async () => {
    const { requests, ref, stepUps, choose, start } = await setup(CLUSTER_DATA, { freshMfa: true });
    await choose(S.aktionNeustart);
    await start();
    expect(stepUps).toHaveLength(1);
    expect(requests).toHaveLength(2);
    expect(requests.every((r) => r.action?.action.case === 'reboot')).toBe(true);
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ id: 'ro-9' }));
  });

  it('validates the unit of a restart before sending anything', async () => {
    const { el, requests, choose, start, ref } = await setup();
    await choose(S.aktionDienst);
    await start();
    expect(requests).toHaveLength(0);
    expect(el.textContent).toContain(S.dienstFehlt);
    typeInto(el.querySelector<HTMLInputElement>('input[id$="-unit"]')!, 'nginx.service');
    await start();
    expect(requests).toHaveLength(1);
    expect(requests[0].action?.action).toEqual(
      expect.objectContaining({
        case: 'restartUnit',
        value: expect.objectContaining({ unit: 'nginx.service' }),
      }),
    );
    expect(ref.close).toHaveBeenCalled();
  });

  it('requires at least one server for the target "selected servers"', async () => {
    const { el, requests, choose, check, start } = await setup();
    await choose(S.zielServer);
    await start();
    expect(requests).toHaveLength(0);
    expect(el.querySelector('[data-testid="start-rollout-servers-error"]')?.textContent).toContain(
      S.keineServer,
    );
    await check('web-02');
    await start();
    expect(requests).toHaveLength(1);
    expect(requests[0].target?.target).toEqual(
      expect.objectContaining({
        case: 'servers',
        value: expect.objectContaining({ serverIds: ['srv-2'] }),
      }),
    );
  });

  it('preselects the given servers without a cluster', async () => {
    const { el, requests, start } = await setup({
      servers: CLUSTER_DATA.servers,
      selectedServerIds: ['srv-1', 'srv-unknown'],
      canReboot: false,
    });
    expect(el.textContent).toContain(S.serverAnzahl(1, 2));
    await start();
    expect(requests[0].target?.target).toEqual(
      expect.objectContaining({
        case: 'servers',
        value: expect.objectContaining({ serverIds: ['srv-1'] }),
      }),
    );
  });

  it('locks reboot options for non-admins', async () => {
    const { el } = await setup({ ...CLUSTER_DATA, canReboot: false });
    const radios = [...el.querySelectorAll<HTMLInputElement>('input[type="radio"]')];
    const locked = radios.filter((r) => r.disabled).map((r) => label(r.closest('label')!));
    expect(locked.some((t) => t.startsWith(S.aktionNeustart))).toBe(true);
    expect(locked.some((t) => t.startsWith(S.neustartImmer))).toBe(true);
    expect(el.textContent).toContain(S.neustartNurAdmin);
  });

  it('shows API errors inline and keeps the dialog open', async () => {
    const { el, ref, start } = await setup(CLUSTER_DATA, {
      fail: new ConnectError('no server to run on', Code.InvalidArgument),
    });
    await start();
    const alert = el.querySelector('[data-testid="start-rollout-error"]')!;
    expect(alert.textContent).toContain(TEXTE.rollouts.fehler.ungueltig);
    expect(alert.textContent).toContain('no server to run on');
    expect(ref.close).not.toHaveBeenCalled();
  });
});
