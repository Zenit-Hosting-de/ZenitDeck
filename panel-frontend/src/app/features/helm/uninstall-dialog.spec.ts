import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { HelmService, type UninstallHelmReleaseRequest } from '../../../gen/zenitdeck/api/v1/helm_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import type { ReleaseRef } from './helm-api';
import { DEFAULT_HELM_SETTINGS, HELM_SETTINGS } from './helm-settings';
import { UninstallDialog, type UninstallDialogResult } from './uninstall-dialog';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.helm.uninstall;
const TH = TEXTE.helm;

async function setup(opts: {
  defaultKeepHistory?: boolean;
  stepUpImpl?: <R>(action: () => Promise<R>) => Promise<R>;
  failWith?: ConnectError;
} = {}) {
  const requests: UninstallHelmReleaseRequest[] = [];
  const transport = createRouterTransport((router) =>
    router.service(HelmService, {
      uninstallRelease: (req) => {
        requests.push(req);
        if (opts.failWith) throw opts.failWith;
        return { jobId: 'job-del-1' };
      },
    }),
  );
  const data: ReleaseRef = { clusterId: 'k1', namespace: 'default', name: 'web' };
  const ref = { close: vi.fn<(r?: UninstallDialogResult) => void>() };
  const stepUp = {
    run: vi.fn(opts.stepUpImpl ?? (<R>(action: () => Promise<R>) => action())),
  };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DIALOG_DATA, useValue: data },
      { provide: DialogRef, useValue: ref },
      { provide: StepUp, useValue: stepUp },
      {
        provide: HELM_SETTINGS,
        useValue: {
          ...DEFAULT_HELM_SETTINGS,
          uninstall: { defaultKeepHistory: opts.defaultKeepHistory ?? false },
        },
      },
    ],
  });
  const fixture = TestBed.createComponent(UninstallDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const submitForm = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
  };
  return { fixture, el, ref, stepUp, requests, submitForm };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('UninstallDialog', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('requires exact release name and valid timeout before submitting', async () => {
    const { el, fixture, stepUp, requests, submitForm } = await setup();
    const confirmBtn = buttonByText(el, T.bestaetigen);
    expect(confirmBtn.disabled).toBe(true);

    const confirmInput = el.querySelector<HTMLInputElement>('#helm-uninstall-confirm')!;
    typeInto(confirmInput, 'Web');
    await settle(fixture);
    expect(text(el)).toContain(T.bestaetigungFalsch);
    expect(confirmBtn.disabled).toBe(true);
    await submitForm();
    expect(stepUp.run).not.toHaveBeenCalled();

    typeInto(confirmInput, 'web');
    typeInto(el.querySelector<HTMLInputElement>('#helm-uninstall-timeout')!, 'bad');
    await settle(fixture);
    expect(confirmBtn.disabled).toBe(true);
    await submitForm();
    expect(requests).toEqual([]);
  });

  it('uninstalls with keepHistory and timeout through StepUp', async () => {
    const { el, fixture, ref, stepUp, requests, submitForm } = await setup({
      defaultKeepHistory: false,
    });
    el.querySelector<HTMLInputElement>('z-checkbox input[type="checkbox"]')!.click();
    typeInto(el.querySelector<HTMLInputElement>('#helm-uninstall-timeout')!, '90');
    typeInto(el.querySelector<HTMLInputElement>('#helm-uninstall-confirm')!, 'web');
    await settle(fixture);
    await submitForm();

    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(requests).toHaveLength(1);
    expect(requests[0]).toMatchObject({
      clusterId: 'k1',
      namespace: 'default',
      name: 'web',
      confirmName: 'web',
      keepHistory: true,
      timeoutSeconds: 90,
    });
    expect(ref.close).toHaveBeenCalledWith('job-del-1');
  });

  it('suppresses errors when StepUp is canceled', async () => {
    const { el, fixture, ref, requests, submitForm } = await setup({
      stepUpImpl: () => Promise.reject(new StepUpCanceledError()),
    });
    typeInto(el.querySelector<HTMLInputElement>('#helm-uninstall-confirm')!, 'web');
    await settle(fixture);
    await submitForm();
    expect(requests).toEqual([]);
    expect(el.querySelector('z-alert')).toBeNull();
    expect(ref.close).not.toHaveBeenCalled();
  });

  it('shows API error alert and closes cleanly on cancel', async () => {
    const { el, fixture, ref, submitForm } = await setup({
      failWith: new ConnectError('release not found', Code.NotFound),
    });
    typeInto(el.querySelector<HTMLInputElement>('#helm-uninstall-confirm')!, 'web');
    await settle(fixture);
    await submitForm();
    expect(text(el)).toContain(T.fehler);
    expect(text(el)).toContain(TH.fehler.nichtGefunden);
    expect(ref.close).not.toHaveBeenCalled();

    buttonByText(el, TH.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith();
  });
});
