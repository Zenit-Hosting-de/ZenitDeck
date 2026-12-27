import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  GetHelmReleaseResponseSchema,
  HelmReleaseStatus,
  HelmService,
  type GetHelmReleaseRequest,
} from '../../../gen/zenitdeck/api/v1/helm_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { buttonByText, settle } from '../clusters/spec-helpers';
import { HelmJobDialog } from './helm-job-dialog';
import { HelmReleaseDetail, releaseFacts } from './helm-release-detail';
import { DEFAULT_HELM_SETTINGS, HELM_SETTINGS } from './helm-settings';
import { RollbackDialog } from './rollback-dialog';
import { UninstallDialog } from './uninstall-dialog';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.helm.release;
const TH = TEXTE.helm;

interface Options {
  role?: Role | null;
  canChange?: boolean;
  status?: HelmReleaseStatus;
  valuesKeys?: string[];
  manifestTruncated?: boolean;
  loadError?: ConnectError;
  stepUpImpl?: <R>(action: () => Promise<R>) => Promise<R>;
  dialogResults?: Partial<Record<'rollback' | 'uninstall' | 'job', string | undefined>>;
}

async function setup(opts: Options = {}) {
  const requests: GetHelmReleaseRequest[] = [];
  const transport = createRouterTransport((router) =>
    router.service(HelmService, {
      getRelease: (req) => {
        requests.push(req);
        if (opts.loadError) throw opts.loadError;
        return {
          release: {
            name: req.name,
            namespace: req.namespace,
            revision: 2,
            chart: 'nginx',
            chartVersion: '15.0.0',
            appVersion: '1.25.0',
            status: opts.status ?? HelmReleaseStatus.DEPLOYED,
          },
          valuesKeys: opts.valuesKeys ?? ['replicaCount'],
          valuesYaml: req.includeValues ? 'replicaCount: 3\n' : '',
          manifest: 'kind: Deployment',
          manifestTruncated: opts.manifestTruncated ?? false,
          notes: 'Installed ok',
          history: [
            {
              revision: 2,
              status: opts.status ?? HelmReleaseStatus.DEPLOYED,
              chart: 'nginx',
              chartVersion: '15.0.0',
            },
            {
              revision: 1,
              status: HelmReleaseStatus.SUPERSEDED,
              chart: 'nginx',
              chartVersion: '14.0.0',
            },
          ],
        };
      },
    }),
  );
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn() };
  const dialog = {
    open: vi.fn((component: unknown) => {
      if (component === RollbackDialog) {
        return { closed: of(opts.dialogResults?.rollback) };
      }
      if (component === UninstallDialog) {
        return { closed: of(opts.dialogResults?.uninstall) };
      }
      if (component === HelmJobDialog) {
        return { closed: of(opts.dialogResults?.job) };
      }
      return { closed: of(undefined) };
    }),
  };
  const stepUp = {
    run: vi.fn(opts.stepUpImpl ?? (<R>(action: () => Promise<R>) => action())),
  };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      { provide: StepUp, useValue: stepUp },
      { provide: HELM_SETTINGS, useValue: DEFAULT_HELM_SETTINGS },
    ],
  });
  if (opts.role !== null) {
    TestBed.inject(SessionStore).set(
      create(UserSchema, { username: 'ada', role: opts.role ?? Role.ADMIN }),
    );
  }
  const fixture = TestBed.createComponent(HelmReleaseDetail);
  fixture.componentRef.setInput('clusterId', 'k1');
  fixture.componentRef.setInput('namespace', 'default');
  fixture.componentRef.setInput('name', 'web');
  fixture.componentRef.setInput('canChange', opts.canChange ?? false);
  await settle(fixture, 6);
  return {
    fixture,
    el: fixture.nativeElement as HTMLElement,
    requests,
    toast,
    dialog,
    stepUp,
  };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';
const hasButton = (el: HTMLElement, name: string) =>
  [...el.querySelectorAll('button')].some((b) => text(b).includes(name));

function selectTab(el: HTMLElement, label: string): void {
  const tab = [...el.querySelectorAll<HTMLButtonElement>('[role="tab"]')].find(
    (t) => text(t) === label,
  );
  if (!tab) {
    throw new Error(`tab "${label}" not found`);
  }
  tab.click();
}

describe('releaseFacts', () => {
  it('returns empty list when release is missing and includes optional fields when set', () => {
    expect(releaseFacts(create(GetHelmReleaseResponseSchema), 'de-DE')).toEqual([]);
    const full = releaseFacts(
      create(GetHelmReleaseResponseSchema, {
        release: {
          namespace: 'apps',
          status: HelmReleaseStatus.DEPLOYED,
          revision: 3,
          chart: 'nginx',
          chartVersion: '15.0.0',
          appVersion: '1.25.0',
          description: 'Initial deploy',
        },
      }),
      'de-DE',
    );
    expect(full.map((i) => i.term)).toEqual([
      T.fakten.namespace,
      T.fakten.status,
      T.fakten.revision,
      T.fakten.chart,
      T.fakten.appVersion,
      T.fakten.erstmals,
      T.fakten.zuletzt,
      T.fakten.beschreibung,
    ]);
  });
});

describe('HelmReleaseDetail', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('shows and runs the values-load button through StepUp for Role.ADMIN', async () => {
    const { fixture, el, requests, toast, stepUp } = await setup({ role: Role.ADMIN });
    expect(requests.map((r) => r.includeValues)).toEqual([false]);
    expect(stepUp.run).not.toHaveBeenCalled();

    selectTab(el, T.tabs.werte);
    await settle(fixture);
    expect(text(el.querySelector('[data-testid="helm-values-keys"]'))).toContain('replicaCount');
    const loadBtn = buttonByText(el, T.werteLaden);
    loadBtn.click();
    await settle(fixture, 6);

    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(requests.map((r) => r.includeValues)).toEqual([false, true]);
    expect(
      (fixture.componentInstance as unknown as { values(): string | undefined }).values(),
    ).toBe('replicaCount: 3\n');
    expect(hasButton(el, T.werteLaden)).toBe(false);
    expect(toast.error).not.toHaveBeenCalled();
  });

  it.each([
    { label: 'Role.OPERATOR', role: Role.OPERATOR, canChange: true },
    { label: 'Role.READONLY', role: Role.READONLY, canChange: false },
    { label: 'signed out', role: null, canChange: false },
  ])('hides the values-load button and blocks showValues() for $label while keeping value keys visible', async ({ role, canChange }) => {
    const { fixture, el, requests, stepUp, toast } = await setup({ role, canChange });
    selectTab(el, T.tabs.werte);
    await settle(fixture);

    expect(text(el.querySelector('[data-testid="helm-values-keys"]'))).toContain('replicaCount');
    expect(hasButton(el, T.werteLaden)).toBe(false);

    await fixture.componentInstance.showValues();
    await settle(fixture);
    expect(stepUp.run).not.toHaveBeenCalled();
    expect(requests.filter((r) => r.includeValues)).toEqual([]);
    expect(toast.error).not.toHaveBeenCalled();
  });

  it('hides the values-load button when there are no valuesKeys', async () => {
    const { fixture, el } = await setup({ role: Role.ADMIN, valuesKeys: [] });
    selectTab(el, T.tabs.werte);
    await settle(fixture);

    expect(text(el)).toContain(T.werteKeine);
    expect(hasButton(el, T.werteLaden)).toBe(false);
  });

  it('suppresses the error toast when StepUp is canceled', async () => {
    const { fixture, requests, toast, stepUp } = await setup({
      role: Role.ADMIN,
      stepUpImpl: () => Promise.reject(new StepUpCanceledError()),
    });
    await fixture.componentInstance.showValues();
    await settle(fixture);
    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(requests.filter((r) => r.includeValues)).toEqual([]);
    expect(toast.error).not.toHaveBeenCalled();
  });

  it('shows an error toast when loading values fails for another reason', async () => {
    const { fixture, toast } = await setup({
      role: Role.ADMIN,
      stepUpImpl: () => Promise.reject(new ConnectError('admin only', Code.PermissionDenied)),
    });
    await fixture.componentInstance.showValues();
    await settle(fixture);
    expect(toast.error).toHaveBeenCalledWith(
      expect.stringContaining(TH.fehler.keineBerechtigung),
      { title: T.werteFehler },
    );
  });

  it('enforces canChange and pending state for upgrade, uninstall, and rollback buttons', async () => {
    const reader = await setup({ role: Role.READONLY, canChange: false });
    expect(hasButton(reader.el, T.upgrade)).toBe(false);
    expect(hasButton(reader.el, T.deinstallieren)).toBe(false);
    selectTab(reader.el, T.tabs.verlauf);
    await settle(reader.fixture);
    expect(reader.el.querySelector(`[aria-label="${T.rollbackLabel(1)}"]`)).toBeNull();
    TestBed.resetTestingModule();

    const pending = await setup({
      role: Role.OPERATOR,
      canChange: true,
      status: HelmReleaseStatus.PENDING_UPGRADE,
    });
    expect(text(pending.el)).toContain(T.laeuft);
    expect(buttonByText(pending.el, T.upgrade).disabled).toBe(true);
    expect(buttonByText(pending.el, T.deinstallieren).disabled).toBe(true);
    selectTab(pending.el, T.tabs.verlauf);
    await settle(pending.fixture);
    expect(pending.el.querySelector(`[aria-label="${T.rollbackLabel(1)}"]`)).toBeNull();
    TestBed.resetTestingModule();

    const op = await setup({ role: Role.OPERATOR, canChange: true });
    expect(buttonByText(op.el, T.upgrade).disabled).toBe(false);
    expect(buttonByText(op.el, T.deinstallieren).disabled).toBe(false);
    selectTab(op.el, T.tabs.verlauf);
    await settle(op.fixture);
    expect(op.el.querySelector(`[aria-label="${T.rollbackLabel(2)}"]`)).toBeNull();
    expect(op.el.querySelector(`[aria-label="${T.rollbackLabel(1)}"]`)).not.toBeNull();
  });

  it('opens RollbackDialog, watches the job, toasts and reloads on confirm only', async () => {
    const ok = await setup({
      role: Role.OPERATOR,
      canChange: true,
      dialogResults: { rollback: 'job-rb-9' },
    });
    await ok.fixture.componentInstance.rollback(1);
    await settle(ok.fixture);
    expect(ok.dialog.open).toHaveBeenCalledWith(RollbackDialog, {
      data: { release: { clusterId: 'k1', namespace: 'default', name: 'web' }, revision: 1 },
    });
    expect(ok.toast.success).toHaveBeenCalledWith(TH.rollback.gestartet('web'));
    expect(ok.dialog.open).toHaveBeenCalledWith(HelmJobDialog, {
      data: { title: TEXTE.updates.auftragArten['helm.rollback'], jobId: 'job-rb-9' },
    });
    expect(ok.requests).toHaveLength(2);
    TestBed.resetTestingModule();

    const canceled = await setup({
      role: Role.OPERATOR,
      canChange: true,
      dialogResults: { rollback: undefined },
    });
    await canceled.fixture.componentInstance.rollback(1);
    await settle(canceled.fixture);
    expect(canceled.toast.success).not.toHaveBeenCalled();
    expect(canceled.dialog.open).toHaveBeenCalledTimes(1);
    expect(canceled.requests).toHaveLength(1);
  });

  it('opens UninstallDialog, watches the job, toasts and emits back on confirm only', async () => {
    const ok = await setup({
      role: Role.OPERATOR,
      canChange: true,
      dialogResults: { uninstall: 'job-del-9' },
    });
    const backSpy = vi.fn();
    ok.fixture.componentInstance.back.subscribe(backSpy);
    await ok.fixture.componentInstance.uninstall();
    await settle(ok.fixture);
    expect(ok.dialog.open).toHaveBeenCalledWith(UninstallDialog, {
      data: { clusterId: 'k1', namespace: 'default', name: 'web' },
    });
    expect(ok.toast.success).toHaveBeenCalledWith(TH.uninstall.gestartet('web'));
    expect(ok.dialog.open).toHaveBeenCalledWith(HelmJobDialog, {
      data: { title: TEXTE.updates.auftragArten['helm.uninstall'], jobId: 'job-del-9' },
    });
    expect(backSpy).toHaveBeenCalledTimes(1);
    TestBed.resetTestingModule();

    const canceled = await setup({
      role: Role.OPERATOR,
      canChange: true,
      dialogResults: { uninstall: undefined },
    });
    const backSpy2 = vi.fn();
    canceled.fixture.componentInstance.back.subscribe(backSpy2);
    await canceled.fixture.componentInstance.uninstall();
    expect(canceled.toast.success).not.toHaveBeenCalled();
    expect(backSpy2).not.toHaveBeenCalled();
  });

  it('watches upgrade job, clears cached values and reloads in afterUpgrade', async () => {
    const { fixture, requests, dialog } = await setup({ role: Role.ADMIN, canChange: true });
    await fixture.componentInstance.showValues();
    expect(
      (fixture.componentInstance as unknown as { values(): string | undefined }).values(),
    ).toBe('replicaCount: 3\n');

    await fixture.componentInstance.afterUpgrade('job-up-1');
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(HelmJobDialog, {
      data: { title: TEXTE.updates.auftragArten['helm.upgrade'], jobId: 'job-up-1' },
    });
    expect(
      (fixture.componentInstance as unknown as { values(): string | undefined }).values(),
    ).toBeUndefined();
    expect(requests.length).toBeGreaterThanOrEqual(3);
  });

  it('shows manifest truncation hint and handles load errors with retry and back button', async () => {
    const trunc = await setup({ role: Role.ADMIN, manifestTruncated: true });
    selectTab(trunc.el, T.tabs.manifest);
    await settle(trunc.fixture);
    expect(text(trunc.el)).toContain(T.manifestGekuerzt);
    const backSpy = vi.fn();
    trunc.fixture.componentInstance.back.subscribe(backSpy);
    buttonByText(trunc.el, T.zurueck).click();
    expect(backSpy).toHaveBeenCalledTimes(1);
    TestBed.resetTestingModule();

    const fail = await setup({
      role: Role.ADMIN,
      loadError: new ConnectError('agent offline', Code.Unavailable),
    });
    expect(text(fail.el)).toContain(T.ladeFehler);
    expect(text(fail.el)).toContain(TH.fehler.offline);
    expect(text(fail.el)).toContain('agent offline');
    buttonByText(fail.el, TH.erneutLaden).click();
    await settle(fail.fixture);
    expect(fail.requests).toHaveLength(2);
  });
});
