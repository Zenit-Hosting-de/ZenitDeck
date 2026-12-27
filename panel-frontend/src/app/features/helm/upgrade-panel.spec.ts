import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { ZToast } from 'zenit-ui';
import {
  HelmReleaseStatus,
  HelmService,
  type GetHelmReleaseRequest,
} from '../../../gen/zenitdeck/api/v1/helm_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { settle } from '../clusters/spec-helpers';
import { DEFAULT_HELM_SETTINGS, HELM_SETTINGS } from './helm-settings';
import { HelmUpgradePanel } from './upgrade-panel';
import { TEXTE } from '../../i18n/texte';

async function setup(stepUpImpl?: <R>(action: () => Promise<R>) => Promise<R>) {
  const requests: GetHelmReleaseRequest[] = [];
  const transport = createRouterTransport((router) =>
    router.service(HelmService, {
      listRepositories: () => ({ repositories: [] }),
      getChart: () => ({ versions: [] }),
      getRelease: (req) => {
        requests.push(req);
        return {
          release: {
            name: req.name,
            namespace: req.namespace,
            revision: 2,
            chart: 'nginx',
            status: HelmReleaseStatus.DEPLOYED,
          },
          valuesYaml: 'replicaCount: 3\n',
        };
      },
    }),
  );
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn() };
  const stepUp = {
    run: vi.fn(stepUpImpl ?? (<R>(action: () => Promise<R>) => action())),
  };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: StepUp, useValue: stepUp },
      { provide: HELM_SETTINGS, useValue: DEFAULT_HELM_SETTINGS },
    ],
  });
  const fixture = TestBed.createComponent(HelmUpgradePanel);
  fixture.componentRef.setInput('release', {
    clusterId: 'k1',
    namespace: 'default',
    name: 'web',
  });
  fixture.componentRef.setInput('chart', 'nginx');
  await settle(fixture, 6);
  return { fixture, requests, toast, stepUp };
}

describe('HelmUpgradePanel', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('loads release values through StepUp', async () => {
    const { fixture, requests, toast, stepUp } = await setup();
    await fixture.componentInstance.loadValues();
    await settle(fixture);
    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(requests).toHaveLength(1);
    expect(requests[0].includeValues).toBe(true);
    expect(toast.info).toHaveBeenCalledWith(TEXTE.helm.upgrade.werteGeladen);
    expect(toast.error).not.toHaveBeenCalled();
  });

  it('suppresses the error toast when StepUp is canceled', async () => {
    const { fixture, requests, toast, stepUp } = await setup(() =>
      Promise.reject(new StepUpCanceledError()),
    );
    await fixture.componentInstance.loadValues();
    await settle(fixture);
    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(requests).toEqual([]);
    expect(toast.error).not.toHaveBeenCalled();
    expect(toast.info).not.toHaveBeenCalled();
  });

  it('shows an error toast when loading values fails for another reason', async () => {
    const { fixture, toast } = await setup(() =>
      Promise.reject(new ConnectError('admin only', Code.PermissionDenied)),
    );
    await fixture.componentInstance.loadValues();
    await settle(fixture);
    expect(toast.error).toHaveBeenCalledTimes(1);
  });
});
