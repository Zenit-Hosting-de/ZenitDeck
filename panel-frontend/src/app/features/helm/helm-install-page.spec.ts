import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  HelmChangeAction,
  HelmPlanSchema,
  HelmService,
  type InstallHelmReleaseRequest,
  type PlanHelmInstallRequest,
} from '../../../gen/zenitdeck/api/v1/helm_pb';
import {
  K8sAgentMode,
  K8sClusterSchema,
  KubernetesService,
  type K8sCluster,
} from '../../../gen/zenitdeck/api/v1/kubernetes_pb';
import { UpdateService } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { DEFAULT_HELM_SETTINGS, HELM_SETTINGS } from './helm-settings';
import { HelmInstallPage, clusterOptions, installKey } from './helm-install-page';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.helm.installation;
const TP = TEXTE.helm.plan;
const TH = TEXTE.helm;

const clusters: K8sCluster[] = [
  create(K8sClusterSchema, { id: 'k2', name: 'staging', mode: K8sAgentMode.READONLY }),
  create(K8sClusterSchema, { id: 'k1', name: 'prod', mode: K8sAgentMode.FULL }),
];

interface Options {
  role?: Role;
  repositoryId?: string;
  chart?: string;
  version?: string;
  cluster?: string;
  maxValuesBytes?: number;
  planError?: ConnectError;
  installError?: ConnectError;
  stepUpImpl?: <R>(action: () => Promise<R>) => Promise<R>;
}

async function setup(opts: Options = {}) {
  const planReqs: PlanHelmInstallRequest[] = [];
  const installReqs: InstallHelmReleaseRequest[] = [];
  const transport = createRouterTransport((router) => {
    router.service(KubernetesService, {
      listClusters: () => ({ clusters }),
    });
    router.service(HelmService, {
      getChart: (req) => ({
        version: req.version || '15.0.0',
        valuesYaml: 'replicaCount: 1\n',
        versions: [{ version: '15.0.0' }, { version: '14.9.0' }],
      }),
      planInstall: (req) => {
        planReqs.push(req);
        if (opts.planError) throw opts.planError;
        return create(HelmPlanSchema, {
          planDigest: 'sha256:plan-1',
          chartVersion: req.chart?.version ?? '15.0.0',
          changes: [{ action: HelmChangeAction.CREATE, kind: 'Deployment', name: req.releaseName }],
        });
      },
      installRelease: (req) => {
        installReqs.push(req);
        if (opts.installError) throw opts.installError;
        return { jobId: 'job-inst-1' };
      },
    });
    router.service(UpdateService, {
      getJob: (req) => ({
        job: {
          id: req.jobId,
          kind: 'helm.install',
          state: 2,
          attempts: 1,
          maxAttempts: 1,
          percent: -1,
        },
      }),
      async *watchJob() {
        // Empty stream keeps embedded JobProgress idle without errors.
      },
    });
  });
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn() };
  const stepUp = {
    run: vi.fn(opts.stepUpImpl ?? (<R>(action: () => Promise<R>) => action())),
  };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: { confirm: vi.fn() } },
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
  TestBed.inject(SessionStore).set(
    create(UserSchema, { username: 'ada', role: opts.role ?? Role.OPERATOR }),
  );
  const fixture = TestBed.createComponent(HelmInstallPage);
  fixture.componentRef.setInput('repositoryId', opts.repositoryId ?? 'r1');
  fixture.componentRef.setInput('chart', opts.chart ?? 'nginx');
  fixture.componentRef.setInput('version', opts.version ?? '15.0.0');
  fixture.componentRef.setInput('cluster', opts.cluster ?? 'k1');
  await settle(fixture, 6);
  const el = fixture.nativeElement as HTMLElement;
  const submitTarget = async () => {
    el.querySelector('#helm-install-target')!.dispatchEvent(
      new Event('submit', { cancelable: true }),
    );
    await settle(fixture);
  };
  return { fixture, el, toast, stepUp, planReqs, installReqs, submitTarget };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('helm-install-page helpers', () => {
  it('sorts clusterOptions and marks readonly clusters', () => {
    expect(clusterOptions(clusters)).toEqual([
      { value: 'k1', label: 'prod' },
      { value: 'k2', label: T.clusterNurLesen('staging') },
    ]);
  });

  it('builds a stable installKey that changes when inputs change', () => {
    const base = {
      clusterId: 'k1',
      namespace: 'default',
      releaseName: 'web',
      chart: { repositoryId: 'r1', chart: 'nginx', version: '1.0.0' },
      valuesYaml: '',
      createNamespace: false,
    };
    expect(installKey(base)).toBe(installKey({ ...base }));
    expect(installKey(base)).not.toBe(installKey({ ...base, valuesYaml: 'a: 1' }));
  });
});

describe('HelmInstallPage', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('warns when repositoryId or chart query params are missing', async () => {
    const { el } = await setup({ repositoryId: '', chart: '' });
    expect(text(el)).toContain(T.fehlendesChart);
    expect(el.querySelector('z-stepper')).toBeNull();
  });

  it('blocks readonly users from installing', async () => {
    const { el } = await setup({ role: Role.READONLY });
    expect(text(el)).toContain(TH.fehler.keineBerechtigung);
    expect(el.querySelector('z-stepper')).toBeNull();
  });

  it('validates target fields and blocks readonly clusters', async () => {
    const { el, fixture, submitTarget } = await setup({ cluster: 'k2' });
    typeInto(el.querySelector<HTMLInputElement>('#helm-install-namespace')!, 'BAD');
    typeInto(el.querySelector<HTMLInputElement>('#helm-install-release')!, '-bad');
    await settle(fixture);
    await submitTarget();

    expect(text(el)).toContain(T.clusterFehlt);
    expect(text(el)).toContain(T.namespaceUngueltig);
    expect(text(el)).toContain(T.releaseUngueltig);
    expect(el.querySelector('#helm-install-target')).not.toBeNull();
  });

  it('completes the 4-step wizard through planInstall and StepUp install', async () => {
    const { el, fixture, toast, stepUp, planReqs, installReqs, submitTarget } = await setup();
    typeInto(el.querySelector<HTMLInputElement>('#helm-install-namespace')!, 'apps');
    typeInto(el.querySelector<HTMLInputElement>('#helm-install-release')!, 'my-web');
    el.querySelector<HTMLInputElement>('z-checkbox input[type="checkbox"]')!.click();
    typeInto(el.querySelector<HTMLSelectElement>('#helm-install-version')!, '14.9.0');
    await settle(fixture);
    await submitTarget();

    // Step 1: values — copy defaults into the editor.
    buttonByText(el, T.standardwerteUebernehmen).click();
    await settle(fixture);
    buttonByText(el, T.planen).click();
    await settle(fixture, 6);

    expect(planReqs).toHaveLength(1);
    expect(planReqs[0]).toMatchObject({
      clusterId: 'k1',
      namespace: 'apps',
      releaseName: 'my-web',
      chart: { repositoryId: 'r1', chart: 'nginx', version: '14.9.0' },
      valuesYaml: 'replicaCount: 1\n',
      createNamespace: true,
    });

    // Step 2: preview shows plan.
    expect(el.querySelector('[data-testid="helm-plan"]')).not.toBeNull();
    buttonByText(el, TH.weiter).click();
    await settle(fixture);

    // Step 3: confirm & install.
    expect(text(el.querySelector('[data-testid="helm-install-summary"]'))).toBe(
      T.bestaetigung('my-web', 'apps', 'prod'),
    );
    buttonByText(el, T.bestaetigen).click();
    await settle(fixture, 6);

    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(installReqs).toHaveLength(1);
    expect(installReqs[0]).toMatchObject({
      planDigest: 'sha256:plan-1',
      options: { wait: true, atomic: false, timeoutSeconds: 0 },
    });
    expect(toast.success).toHaveBeenCalledWith(T.gestartet('my-web'));
    expect(el.querySelector('app-job-progress')).not.toBeNull();
  });

  it('rejects oversized values YAML before planning', async () => {
    const { el, fixture, planReqs, submitTarget } = await setup({ maxValuesBytes: 10 });
    await submitTarget();

    const editor = el.querySelector<HTMLTextAreaElement>('app-ph-code-editor textarea')!;
    typeInto(editor, 'ä'.repeat(6)); // 12 UTF-8 bytes > 10
    await settle(fixture);

    expect(buttonByText(el, T.planen).disabled).toBe(true);
    expect(planReqs).toEqual([]);
  });

  it('shows plan errors on step 1 without advancing', async () => {
    const { el, fixture, submitTarget } = await setup({
      planError: new ConnectError('chart missing', Code.NotFound),
    });
    await submitTarget();
    buttonByText(el, T.planen).click();
    await settle(fixture);

    expect(text(el.querySelector('[data-testid="helm-install-error"]'))).toContain(T.planFehler);
    expect(text(el.querySelector('[data-testid="helm-install-error"]'))).toContain(
      TH.fehler.nichtGefunden,
    );
    expect(buttonByText(el, T.planen)).toBeDefined();
  });

  it('invalidates the plan when inputs change on step 2', async () => {
    const { el, fixture, submitTarget } = await setup();
    await submitTarget();
    buttonByText(el, T.planen).click();
    await settle(fixture);

    // Mutate valuesYaml indirectly via returning to step 1 and editing.
    buttonByText(el, TH.zurueck).click();
    await settle(fixture);
    const editor = el.querySelector<HTMLTextAreaElement>('app-ph-code-editor textarea')!;
    typeInto(editor, 'replicaCount: 9\n');
    await settle(fixture);

    expect(
      (fixture.componentInstance as unknown as { plan(): unknown }).plan(),
    ).toBeUndefined();
    (fixture.componentInstance as unknown as { step: { set(v: number): void } }).step.set(2);
    await settle(fixture);
    expect(text(el)).toContain(TP.veraltet);
    expect(buttonByText(el, TH.weiter).disabled).toBe(true);
  });

  it('suppresses errors on StepUp cancel and displays non-cancel install errors', async () => {
    const canceled = await setup({
      stepUpImpl: () => Promise.reject(new StepUpCanceledError()),
    });
    await canceled.submitTarget();
    buttonByText(canceled.el, T.planen).click();
    await settle(canceled.fixture);
    buttonByText(canceled.el, TH.weiter).click();
    await settle(canceled.fixture);
    buttonByText(canceled.el, T.bestaetigen).click();
    await settle(canceled.fixture);
    expect(canceled.installReqs).toEqual([]);
    expect(canceled.el.querySelector('[data-testid="helm-install-error"]')).toBeNull();
    TestBed.resetTestingModule();

    const failed = await setup({
      installError: new ConnectError('plan digest mismatch', Code.Aborted),
    });
    await failed.submitTarget();
    buttonByText(failed.el, T.planen).click();
    await settle(failed.fixture);
    buttonByText(failed.el, TH.weiter).click();
    await settle(failed.fixture);
    buttonByText(failed.el, T.bestaetigen).click();
    await settle(failed.fixture);
    expect(text(failed.el.querySelector('[data-testid="helm-install-error"]'))).toContain(
      T.startFehler,
    );
    expect(text(failed.el.querySelector('[data-testid="helm-install-error"]'))).toContain(
      TH.fehler.planVeraltet,
    );
  });

  it('no-ops install() when there is no valid plan or apply options', async () => {
    const { fixture, stepUp, submitTarget } = await setup();
    await fixture.componentInstance.install();
    expect(stepUp.run).not.toHaveBeenCalled();

    await submitTarget();
    buttonByText(fixture.nativeElement as HTMLElement, T.planen).click();
    await settle(fixture);
    buttonByText(fixture.nativeElement as HTMLElement, TH.weiter).click();
    await settle(fixture);
    typeInto(
      (fixture.nativeElement as HTMLElement).querySelector<HTMLInputElement>(
        'input[inputmode="numeric"]',
      )!,
      '99999',
    );
    await settle(fixture);
    await fixture.componentInstance.install();
    expect(stepUp.run).not.toHaveBeenCalled();
  });
});
