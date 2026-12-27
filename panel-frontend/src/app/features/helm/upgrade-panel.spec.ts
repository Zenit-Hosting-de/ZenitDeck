import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  HelmChangeAction,
  HelmPlanSchema,
  HelmReleaseStatus,
  HelmService,
  type GetHelmReleaseRequest,
  type PlanHelmUpgradeRequest,
  type UpgradeHelmReleaseRequest,
} from '../../../gen/zenitdeck/api/v1/helm_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { DEFAULT_HELM_SETTINGS, HELM_SETTINGS } from './helm-settings';
import { HelmUpgradePanel } from './upgrade-panel';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.helm.upgrade;
const TI = TEXTE.helm.installation;
const TH = TEXTE.helm;

interface Options {
  role?: Role | null;
  repositoryId?: string;
  currentVersion?: string;
  maxValuesBytes?: number;
  planError?: ConnectError;
  upgradeError?: ConnectError;
  stepUpImpl?: <R>(action: () => Promise<R>) => Promise<R>;
}

async function setup(opts: Options = {}) {
  const getRequests: GetHelmReleaseRequest[] = [];
  const planRequests: PlanHelmUpgradeRequest[] = [];
  const upgradeRequests: UpgradeHelmReleaseRequest[] = [];
  const transport = createRouterTransport((router) =>
    router.service(HelmService, {
      listRepositories: () => ({
        repositories: [{ id: 'r1', name: 'bitnami' }],
      }),
      getChart: () => ({
        versions: [{ version: '16.0.0' }, { version: '15.0.0' }],
      }),
      getRelease: (req) => {
        getRequests.push(req);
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
      planUpgrade: (req) => {
        planRequests.push(req);
        if (opts.planError) throw opts.planError;
        return create(HelmPlanSchema, {
          planDigest: 'sha256:upg-1',
          chartVersion: req.chart?.version ?? '16.0.0',
          currentRevision: 2,
          changes: [{ action: HelmChangeAction.UPDATE, kind: 'Deployment', name: req.releaseName }],
        });
      },
      upgradeRelease: (req) => {
        upgradeRequests.push(req);
        if (opts.upgradeError) throw opts.upgradeError;
        return { jobId: 'job-upg-1' };
      },
    }),
  );
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn() };
  const stepUp = {
    run: vi.fn(opts.stepUpImpl ?? (<R>(action: () => Promise<R>) => action())),
  };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: StepUp, useValue: stepUp },
      {
        provide: HELM_SETTINGS,
        useValue: {
          ...DEFAULT_HELM_SETTINGS,
          maxValuesBytes: opts.maxValuesBytes ?? DEFAULT_HELM_SETTINGS.maxValuesBytes,
        },
      },
    ],
  });
  if (opts.role !== null) {
    TestBed.inject(SessionStore).set(
      create(UserSchema, { username: 'ada', role: opts.role ?? Role.OPERATOR }),
    );
  }
  const fixture = TestBed.createComponent(HelmUpgradePanel);
  fixture.componentRef.setInput('release', {
    clusterId: 'k1',
    namespace: 'default',
    name: 'web',
  });
  fixture.componentRef.setInput('chart', 'nginx');
  fixture.componentRef.setInput('repositoryId', opts.repositoryId ?? 'r1');
  fixture.componentRef.setInput('currentVersion', opts.currentVersion ?? '14.0.0');
  await settle(fixture, 6);
  return {
    fixture,
    el: fixture.nativeElement as HTMLElement,
    requests: getRequests,
    planRequests,
    upgradeRequests,
    toast,
    stepUp,
  };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('HelmUpgradePanel', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('loads release values through StepUp for Role.ADMIN', async () => {
    const { fixture, el, requests, toast, stepUp } = await setup({ role: Role.ADMIN });
    expect(buttonByText(el, T.werteLaden)).toBeTruthy();
    await fixture.componentInstance.loadValues();
    await settle(fixture);
    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(requests).toHaveLength(1);
    expect(requests[0].includeValues).toBe(true);
    expect(toast.info).toHaveBeenCalledWith(T.werteGeladen);
    expect(toast.error).not.toHaveBeenCalled();
  });

  it.each([
    { label: 'Role.OPERATOR', role: Role.OPERATOR },
    { label: 'Role.READONLY', role: Role.READONLY },
    { label: 'signed out', role: null },
  ])('hides the values-load button and blocks loadValues() for $label', async ({ role }) => {
    const { fixture, el, requests, toast, stepUp } = await setup({ role });
    expect([...el.querySelectorAll('button')].some((b) => text(b).includes(T.werteLaden))).toBe(
      false,
    );
    await fixture.componentInstance.loadValues();
    await settle(fixture);
    expect(stepUp.run).not.toHaveBeenCalled();
    expect(requests).toEqual([]);
    expect(toast.info).not.toHaveBeenCalled();
    expect(toast.error).not.toHaveBeenCalled();
  });

  it('suppresses the error toast when StepUp is canceled', async () => {
    const { fixture, requests, toast, stepUp } = await setup({
      role: Role.ADMIN,
      stepUpImpl: () => Promise.reject(new StepUpCanceledError()),
    });
    await fixture.componentInstance.loadValues();
    await settle(fixture);
    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(requests).toEqual([]);
    expect(toast.error).not.toHaveBeenCalled();
    expect(toast.info).not.toHaveBeenCalled();
  });

  it('shows an error toast when loading values fails for another reason', async () => {
    const { fixture, toast } = await setup({
      role: Role.ADMIN,
      stepUpImpl: () => Promise.reject(new ConnectError('admin only', Code.PermissionDenied)),
    });
    await fixture.componentInstance.loadValues();
    await settle(fixture);
    expect(toast.error).toHaveBeenCalledTimes(1);
  });

  it('warns when repositoryId is missing and disables planning', async () => {
    const { el } = await setup({ repositoryId: '' });
    expect(text(el)).toContain(T.keinRepository);
    expect(buttonByText(el, TI.planen).disabled).toBe(true);
  });

  it('keeps currentVersion in the version select, computes plan, invalidates on edit, and starts upgrade', async () => {
    const { fixture, el, planRequests, upgradeRequests, stepUp, toast } = await setup();
    const versionSelect = el.querySelector<HTMLSelectElement>('#helm-upgrade-version')!;
    expect([...versionSelect.options].map((o) => o.value)).toEqual(['14.0.0', '16.0.0', '15.0.0']);

    typeInto(versionSelect, '16.0.0');
    const editor = el.querySelector<HTMLTextAreaElement>('app-ph-code-editor textarea')!;
    typeInto(editor, 'replicaCount: 4\n');
    await settle(fixture);

    buttonByText(el, TI.planen).click();
    await settle(fixture, 6);
    expect(planRequests).toHaveLength(1);
    expect(planRequests[0]).toMatchObject({
      clusterId: 'k1',
      namespace: 'default',
      releaseName: 'web',
      chart: { repositoryId: 'r1', chart: 'nginx', version: '16.0.0' },
      valuesYaml: 'replicaCount: 4\n',
    });
    expect(el.querySelector('[data-testid="helm-plan"]')).not.toBeNull();

    // Editing values drops the computed plan.
    typeInto(editor, 'replicaCount: 5\n');
    await settle(fixture);
    expect(el.querySelector('[data-testid="helm-plan"]')).toBeNull();

    buttonByText(el, TI.planen).click();
    await settle(fixture, 6);
    const startedSpy = vi.fn();
    fixture.componentInstance.started.subscribe(startedSpy);
    buttonByText(el, T.bestaetigen).click();
    await settle(fixture, 6);

    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(upgradeRequests).toHaveLength(1);
    expect(upgradeRequests[0]).toMatchObject({
      planDigest: 'sha256:upg-1',
      options: { wait: true, atomic: false, timeoutSeconds: 0 },
    });
    expect(toast.success).toHaveBeenCalledWith(T.gestartet('web'));
    expect(startedSpy).toHaveBeenCalledWith('job-upg-1');
  });

  it('disables planning for oversized values YAML and emits canceled on cancel click', async () => {
    const { fixture, el } = await setup({ maxValuesBytes: 8 });
    typeInto(el.querySelector<HTMLTextAreaElement>('app-ph-code-editor textarea')!, '123456789');
    await settle(fixture);
    expect(buttonByText(el, TI.planen).disabled).toBe(true);

    const cancelSpy = vi.fn();
    fixture.componentInstance.canceled.subscribe(cancelSpy);
    buttonByText(el, T.abbrechen).click();
    expect(cancelSpy).toHaveBeenCalledTimes(1);
  });

  it('shows plan errors and suppresses errors when upgrade StepUp is canceled', async () => {
    const planFail = await setup({
      planError: new ConnectError('bad yaml', Code.InvalidArgument),
    });
    buttonByText(planFail.el, TI.planen).click();
    await settle(planFail.fixture);
    expect(text(planFail.el.querySelector('[data-testid="helm-upgrade-error"]'))).toContain(
      TI.planFehler,
    );
    expect(text(planFail.el.querySelector('[data-testid="helm-upgrade-error"]'))).toContain(
      TH.fehler.ungueltig,
    );
    TestBed.resetTestingModule();

    const cancelUpgrade = await setup({
      stepUpImpl: () => Promise.reject(new StepUpCanceledError()),
    });
    buttonByText(cancelUpgrade.el, TI.planen).click();
    await settle(cancelUpgrade.fixture);
    buttonByText(cancelUpgrade.el, T.bestaetigen).click();
    await settle(cancelUpgrade.fixture);
    expect(cancelUpgrade.upgradeRequests).toEqual([]);
    expect(cancelUpgrade.el.querySelector('[data-testid="helm-upgrade-error"]')).toBeNull();
    TestBed.resetTestingModule();

    const failUpgrade = await setup({
      upgradeError: new ConnectError('plan expired', Code.FailedPrecondition),
    });
    buttonByText(failUpgrade.el, TI.planen).click();
    await settle(failUpgrade.fixture);
    buttonByText(failUpgrade.el, T.bestaetigen).click();
    await settle(failUpgrade.fixture);
    expect(text(failUpgrade.el.querySelector('[data-testid="helm-upgrade-error"]'))).toContain(
      T.startFehler,
    );
    expect(text(failUpgrade.el.querySelector('[data-testid="helm-upgrade-error"]'))).toContain(
      TH.fehler.planVeraltet,
    );
  });

  it('no-ops start() when no plan or invalid apply options exist', async () => {
    const { fixture, el, stepUp } = await setup();
    await fixture.componentInstance.start();
    expect(stepUp.run).not.toHaveBeenCalled();

    buttonByText(el, TI.planen).click();
    await settle(fixture);
    typeInto(el.querySelector<HTMLInputElement>('input[inputmode="numeric"]')!, 'abc');
    await settle(fixture);
    await fixture.componentInstance.start();
    expect(stepUp.run).not.toHaveBeenCalled();
  });
});
