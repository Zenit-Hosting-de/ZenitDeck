import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { HelmService, type RollbackHelmReleaseRequest } from '../../../gen/zenitdeck/api/v1/helm_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { DEFAULT_HELM_SETTINGS, HELM_SETTINGS } from './helm-settings';
import { RollbackDialog, type RollbackDialogData, type RollbackDialogResult } from './rollback-dialog';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.helm.rollback;
const TH = TEXTE.helm;

async function setup(opts: {
  stepUpImpl?: <R>(action: () => Promise<R>) => Promise<R>;
  failWith?: ConnectError;
} = {}) {
  const requests: RollbackHelmReleaseRequest[] = [];
  const transport = createRouterTransport((router) =>
    router.service(HelmService, {
      rollbackRelease: (req) => {
        requests.push(req);
        if (opts.failWith) throw opts.failWith;
        return { jobId: 'job-rb-1' };
      },
    }),
  );
  const data: RollbackDialogData = {
    release: { clusterId: 'k1', namespace: 'default', name: 'web' },
    revision: 1,
  };
  const ref = { close: vi.fn<(r?: RollbackDialogResult) => void>() };
  const stepUp = {
    run: vi.fn(opts.stepUpImpl ?? (<R>(action: () => Promise<R>) => action())),
  };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DIALOG_DATA, useValue: data },
      { provide: DialogRef, useValue: ref },
      { provide: StepUp, useValue: stepUp },
      { provide: HELM_SETTINGS, useValue: DEFAULT_HELM_SETTINGS },
    ],
  });
  const fixture = TestBed.createComponent(RollbackDialog);
  await settle(fixture);
  return { fixture, el: fixture.nativeElement as HTMLElement, ref, stepUp, requests };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('RollbackDialog', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('hides atomic option, validates timeout, and starts rollback through StepUp', async () => {
    const { el, fixture, ref, stepUp, requests } = await setup();
    expect(text(el)).toContain(T.titel('web', 1));
    // Only the "wait" checkbox is rendered when allowAtomic is false.
    expect(el.querySelectorAll('z-checkbox')).toHaveLength(1);

    const timeoutInput = el.querySelector<HTMLInputElement>('input[inputmode="numeric"]')!;
    typeInto(timeoutInput, '99999');
    await settle(fixture);
    const confirm = buttonByText(el, T.bestaetigen);
    expect(confirm.disabled).toBe(true);
    await fixture.componentInstance.start();
    expect(stepUp.run).not.toHaveBeenCalled();

    typeInto(timeoutInput, '180');
    await settle(fixture);
    expect(confirm.disabled).toBe(false);
    confirm.click();
    await settle(fixture);

    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(requests).toHaveLength(1);
    expect(requests[0]).toMatchObject({
      clusterId: 'k1',
      namespace: 'default',
      name: 'web',
      revision: 1,
      options: { wait: true, atomic: false, timeoutSeconds: 180 },
    });
    expect(ref.close).toHaveBeenCalledWith('job-rb-1');
  });

  it('suppresses errors when StepUp is canceled', async () => {
    const { el, fixture, ref, stepUp, requests } = await setup({
      stepUpImpl: () => Promise.reject(new StepUpCanceledError()),
    });
    buttonByText(el, T.bestaetigen).click();
    await settle(fixture);
    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(requests).toEqual([]);
    expect(el.querySelector('z-alert')).toBeNull();
    expect(ref.close).not.toHaveBeenCalled();
  });

  it('shows an error alert on API failure and keeps dialog open', async () => {
    const { el, fixture, ref } = await setup({
      failWith: new ConnectError('cluster is readonly', Code.FailedPrecondition),
    });
    buttonByText(el, T.bestaetigen).click();
    await settle(fixture);
    expect(text(el)).toContain(T.fehler);
    expect(text(el)).toContain(TH.fehler.nurLesen);
    expect(ref.close).not.toHaveBeenCalled();

    buttonByText(el, TH.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith();
  });
});
