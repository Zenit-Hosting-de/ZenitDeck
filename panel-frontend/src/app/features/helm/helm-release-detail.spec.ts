import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import {
  HelmReleaseStatus,
  HelmService,
  type GetHelmReleaseRequest,
} from '../../../gen/zenitdeck/api/v1/helm_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { settle } from '../clusters/spec-helpers';
import { HelmReleaseDetail } from './helm-release-detail';
import { DEFAULT_HELM_SETTINGS, HELM_SETTINGS } from './helm-settings';

async function setup(stepUpImpl?: <R>(action: () => Promise<R>) => Promise<R>) {
  const requests: GetHelmReleaseRequest[] = [];
  const transport = createRouterTransport((router) =>
    router.service(HelmService, {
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
          valuesKeys: ['replicaCount'],
          valuesYaml: req.includeValues ? 'replicaCount: 3\n' : '',
          history: [{ revision: 2, status: HelmReleaseStatus.DEPLOYED }],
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
      { provide: ZDialog, useValue: { open: vi.fn(() => ({ closed: of(undefined) })) } },
      { provide: ZToast, useValue: toast },
      { provide: StepUp, useValue: stepUp },
      { provide: HELM_SETTINGS, useValue: DEFAULT_HELM_SETTINGS },
    ],
  });
  const fixture = TestBed.createComponent(HelmReleaseDetail);
  fixture.componentRef.setInput('clusterId', 'k1');
  fixture.componentRef.setInput('namespace', 'default');
  fixture.componentRef.setInput('name', 'web');
  await settle(fixture, 6);
  return { fixture, requests, toast, stepUp };
}

describe('HelmReleaseDetail', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('loads values through StepUp without gating the initial metadata read', async () => {
    const { fixture, requests, toast, stepUp } = await setup();
    expect(requests.map((r) => r.includeValues)).toEqual([false]);
    expect(stepUp.run).not.toHaveBeenCalled();

    await fixture.componentInstance.showValues();
    await settle(fixture);
    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(requests.map((r) => r.includeValues)).toEqual([false, true]);
    expect(
      (fixture.componentInstance as unknown as { values(): string | undefined }).values(),
    ).toBe('replicaCount: 3\n');
    expect(toast.error).not.toHaveBeenCalled();
  });

  it('suppresses the error toast when StepUp is canceled', async () => {
    const { fixture, requests, toast, stepUp } = await setup(() =>
      Promise.reject(new StepUpCanceledError()),
    );
    await fixture.componentInstance.showValues();
    await settle(fixture);
    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(requests.filter((r) => r.includeValues)).toEqual([]);
    expect(toast.error).not.toHaveBeenCalled();
  });

  it('shows an error toast when loading values fails for another reason', async () => {
    const { fixture, toast } = await setup(() =>
      Promise.reject(new ConnectError('admin only', Code.PermissionDenied)),
    );
    await fixture.componentInstance.showValues();
    await settle(fixture);
    expect(toast.error).toHaveBeenCalledTimes(1);
  });
});
