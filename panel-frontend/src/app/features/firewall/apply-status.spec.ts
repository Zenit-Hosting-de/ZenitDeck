import { TestBed } from '@angular/core/testing';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { ZToast } from 'zenit-ui';
import {
  FirewallApplyState,
  FirewallService,
  type FirewallApply,
} from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { JobState, UpdateService } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { ApplyStatus } from './apply-status';
import { DEFAULT_FIREWALL_SETTINGS, FIREWALL_SETTINGS } from './firewall-settings';
import { buttonByLabel, buttonByText, find, settle } from './spec-helpers';
import { testApply, testWarning } from './testing';
import { TEXTE } from '../../i18n/texte';

const A = TEXTE.firewall.anwendung;

async function setup(
  sequence: FirewallApply[],
  options: {
    canWrite?: boolean;
    statusPollMs?: number;
    statusPollMaxBackoffMs?: number;
    rollbackError?: unknown;
    stepUpRun?: <T>(fn: () => Promise<T>) => Promise<T>;
  } = {},
) {
  let call = 0;
  const rollbacks: string[] = [];
  const transport = createRouterTransport((router) => {
    router.service(FirewallService, {
      getApplyStatus: () => ({ apply: sequence[Math.min(call++, sequence.length - 1)] }),
      rollbackFirewall: (req) => {
        rollbacks.push(req.applyId);
        if (options.rollbackError) {
          throw options.rollbackError;
        }
        return { apply: testApply({ state: FirewallApplyState.ROLLED_BACK }) };
      },
    });
    router.service(UpdateService, {
      getJob: (req) => ({
        job: { id: req.jobId, kind: 'firewall.apply', state: JobState.RUNNING, percent: 50 },
      }),
      async *watchJob() {
        yield { line: 'applying rules', state: JobState.RUNNING, percent: 50 };
      },
    });
  });
  const toast = { success: vi.fn(), error: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      {
        provide: StepUp,
        useValue: { run: options.stepUpRun ?? (<T>(fn: () => Promise<T>) => fn()) },
      },
      {
        provide: FIREWALL_SETTINGS,
        useValue: {
          ...DEFAULT_FIREWALL_SETTINGS,
          statusPollMs: options.statusPollMs ?? 200,
          statusPollMaxBackoffMs: options.statusPollMaxBackoffMs ?? 15_000,
        },
      },
    ],
  });
  const fixture = TestBed.createComponent(ApplyStatus);
  fixture.componentRef.setInput('applyId', 'apply-1');
  fixture.componentRef.setInput('serverId', 'srv-1');
  fixture.componentRef.setInput('canWrite', options.canWrite ?? true);
  const finished = vi.fn();
  const closed = vi.fn();
  fixture.componentInstance.finished.subscribe(finished);
  fixture.componentInstance.closed.subscribe(closed);
  await settle(fixture);
  return { fixture, el: fixture.nativeElement as HTMLElement, finished, closed, rollbacks, toast };
}

const wait = (ms: number) => new Promise((r) => setTimeout(r, ms));

describe('ApplyStatus', () => {
  it('shows the countdown while waiting and the confirmation at the end', async () => {
    const now = new Date();
    const { fixture, el, finished, closed } = await setup(
      [testApply({}, now), testApply({ state: FirewallApplyState.CONFIRMED }, now)],
      { statusPollMs: 450 },
    );
    expect(find(el, '[data-testid="apply-state"]').textContent).toContain(A.zustand['applied']);
    expect(find(el, '[data-testid="apply-countdown"]').textContent).toMatch(
      /Rollback in [01]:\d\d/,
    );
    expect(el.textContent).toContain(A.angewendetText);

    await wait(520);
    await settle(fixture);
    expect(find(el, '[data-testid="apply-state"]').textContent).toContain(A.zustand['confirmed']);
    expect(el.querySelector('[data-testid="apply-countdown"]')).toBeNull();
    expect(find(el, '[data-testid="apply-outcome"]').textContent).toContain(A.bestaetigtTitel);
    expect(finished).toHaveBeenCalledTimes(1);

    buttonByLabel(el, A.schliessen).click();
    expect(closed).toHaveBeenCalledTimes(1);
    fixture.destroy();
  });

  it('hides rollback button when canWrite is false (readonly)', async () => {
    const { fixture, el } = await setup([testApply()], { canWrite: false });
    expect(el.querySelector('[data-testid="apply-rollback"]')).toBeNull();
    fixture.destroy();
  });

  it('renders PLANNED, FAILED and ROLLED_BACK fallback states properly', async () => {
    const planned = await setup([testApply({ state: FirewallApplyState.PLANNED })], {
      statusPollMs: 60_000,
    });
    expect(find(planned.el, '[data-testid="apply-outcome"]').textContent).toContain(A.geplantText);
    expect(planned.el.querySelector('[data-testid="apply-countdown"]')).toBeNull();
    expect(planned.el.querySelector('[data-testid="apply-rollback"]')).toBeNull();
    expect(planned.finished).not.toHaveBeenCalled();
    planned.fixture.destroy();

    TestBed.resetTestingModule();
    const failed = await setup([
      testApply({ state: FirewallApplyState.FAILED, error: 'nft syntax error' }),
    ]);
    expect(find(failed.el, '[data-testid="apply-outcome"]').textContent).toContain(A.fehlerTitel);
    expect(failed.el.textContent).toContain('nft syntax error');
    expect(failed.finished).toHaveBeenCalledWith(
      expect.objectContaining({ state: FirewallApplyState.FAILED }),
    );
    failed.fixture.destroy();

    TestBed.resetTestingModule();
    const rolledBack = await setup([
      testApply({ state: FirewallApplyState.ROLLED_BACK, error: '' }),
    ]);
    expect(find(rolledBack.el, '[data-testid="apply-outcome"]').textContent).toContain(
      A.zurueckText,
    );
    rolledBack.fixture.destroy();
  });

  it('reports expired or missing rollback deadlines and all optional fact items', async () => {
    const past = new Date(Date.now() - 5_000);
    const { fixture, el } = await setup(
      [
        testApply({
          templateName: 'k3s node',
          createdBy: '',
          appliedAt: timestampFromDate(past),
          finishedAt: timestampFromDate(new Date()),
          rollbackDeadline: timestampFromDate(past),
          warnings: [testWarning()],
          revertsApplyId: 'apply-0',
        }),
      ],
      { statusPollMs: 60_000 },
    );
    expect(find(el, '[data-testid="apply-countdown"]').textContent).toContain(
      A.countdownAbgelaufen,
    );
    expect(el.textContent).toContain('k3s node');
    expect(el.textContent).toContain('apply-0');
    expect(el.textContent).toContain(A.fakten.warnungen);
    expect(el.textContent).toContain(A.fakten.angewendet);
    expect(el.textContent).toContain(A.fakten.beendet);
    fixture.destroy();

    TestBed.resetTestingModule();
    const noDeadline = await setup([testApply({ rollbackDeadline: undefined })], {
      statusPollMs: 60_000,
    });
    expect(noDeadline.el.querySelector('[data-testid="apply-countdown"]')).toBeNull();
    noDeadline.fixture.destroy();
  });

  it('reports a rollback by the agent', async () => {
    const { el, finished } = await setup([
      testApply({
        state: FirewallApplyState.ROLLED_BACK,
        error: 'no confirmation before the deadline',
      }),
    ]);
    expect(find(el, '[data-testid="apply-outcome"]').textContent).toContain(A.zurueckTitel);
    expect(el.textContent).toContain('no confirmation before the deadline');
    expect(finished).toHaveBeenCalledWith(
      expect.objectContaining({ state: FirewallApplyState.ROLLED_BACK }),
    );
    expect(el.querySelector('[data-testid="apply-rollback"]')).toBeNull();
  });

  it('rolls a pending apply back on request', async () => {
    const { fixture, el, rollbacks, toast } = await setup([testApply()]);
    find<HTMLButtonElement>(el, '[data-testid="apply-rollback"]').click();
    await settle(fixture, 6);
    expect(rollbacks).toEqual(['apply-1']);
    expect(toast.success).toHaveBeenCalledWith(A.zurueckGestartet);
    fixture.destroy();
  });

  it('shows toast error when rollback fails or StepUp is canceled', async () => {
    const failed = await setup([testApply()], {
      statusPollMs: 60_000,
      rollbackError: new ConnectError('agent offline', Code.FailedPrecondition),
    });
    find<HTMLButtonElement>(failed.el, '[data-testid="apply-rollback"]').click();
    await settle(failed.fixture, 6);
    expect(failed.toast.error).toHaveBeenCalledWith(TEXTE.firewall.fehler.vorbedingung, {
      title: A.zurueckFehler,
    });
    failed.fixture.destroy();

    TestBed.resetTestingModule();
    const canceled = await setup([testApply()], {
      statusPollMs: 60_000,
      stepUpRun: () => Promise.reject(new StepUpCanceledError()),
    });
    find<HTMLButtonElement>(canceled.el, '[data-testid="apply-rollback"]').click();
    await settle(canceled.fixture, 6);
    expect(canceled.toast.error).toHaveBeenCalledWith(TEXTE.firewall.fehler.abgebrochen, {
      title: A.zurueckFehler,
    });
    canceled.fixture.destroy();
  });

  it('toggles job progress view open and closed', async () => {
    const { fixture, el } = await setup([testApply({ jobId: 'job-77' })], {
      statusPollMs: 60_000,
    });
    expect(el.querySelector('app-job-progress')).toBeNull();
    buttonByText(el, A.auftragZeigen).click();
    await settle(fixture, 6);
    expect(el.querySelector('app-job-progress')).not.toBeNull();
    buttonByText(el, A.auftragVerbergen).click();
    await settle(fixture);
    expect(el.querySelector('app-job-progress')).toBeNull();
    fixture.destroy();
  });

  it('shows polling error with exponential backoff and recovers when status succeeds', async () => {
    let calls = 0;
    const transport = createRouterTransport((router) =>
      router.service(FirewallService, {
        getApplyStatus: () => {
          calls++;
          if (calls <= 2) {
            throw new ConnectError('temporary outage', Code.Unavailable);
          }
          return { apply: testApply({ state: FirewallApplyState.CONFIRMED }) };
        },
      }),
    );
    const toast = { success: vi.fn(), error: vi.fn() };
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: ZToast, useValue: toast },
        { provide: StepUp, useValue: { run: <T>(fn: () => Promise<T>) => fn() } },
        {
          provide: FIREWALL_SETTINGS,
          useValue: {
            ...DEFAULT_FIREWALL_SETTINGS,
            statusPollMs: 30,
            statusPollMaxBackoffMs: 60,
          },
        },
      ],
    });
    const fixture = TestBed.createComponent(ApplyStatus);
    fixture.componentRef.setInput('applyId', 'apply-1');
    fixture.componentRef.setInput('serverId', 'srv-1');
    const finished = vi.fn();
    fixture.componentInstance.finished.subscribe(finished);
    await settle(fixture);

    const el = fixture.nativeElement as HTMLElement;
    expect(find(el, '[role="status"]').textContent).toContain(A.statusFehler);

    await wait(220);
    await settle(fixture);
    expect(calls).toBe(3);
    expect(el.querySelector('[role="status"]')).toBeNull();
    expect(finished).toHaveBeenCalledTimes(1);
    fixture.destroy();
  });

  it('cleans up visibility listener and does not emit after destroy while poll is in flight', async () => {
    let resolvePoll!: (value: { apply: FirewallApply }) => void;
    const removeSpy = vi.spyOn(document, 'removeEventListener');
    const transport = createRouterTransport((router) =>
      router.service(FirewallService, {
        getApplyStatus: () =>
          new Promise<{ apply: FirewallApply }>((resolve) => {
            resolvePoll = resolve;
          }),
      }),
    );
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn() } },
        { provide: StepUp, useValue: { run: <T>(fn: () => Promise<T>) => fn() } },
        {
          provide: FIREWALL_SETTINGS,
          useValue: { ...DEFAULT_FIREWALL_SETTINGS, statusPollMs: 60_000 },
        },
      ],
    });
    const fixture = TestBed.createComponent(ApplyStatus);
    fixture.componentRef.setInput('applyId', 'apply-1');
    fixture.componentRef.setInput('serverId', 'srv-1');
    const finished = vi.fn();
    fixture.componentInstance.finished.subscribe(finished);
    await settle(fixture, 2);

    fixture.destroy();
    expect(removeSpy).toHaveBeenCalledWith('visibilitychange', expect.any(Function));
    resolvePoll({ apply: testApply({ state: FirewallApplyState.CONFIRMED }) });
    await wait(50);
    expect(finished).not.toHaveBeenCalled();
    removeSpy.mockRestore();
  });

  it('does not restart polling or toast when destroyed while rollback is in flight', async () => {
    let resolveRollback!: (value: { apply: FirewallApply }) => void;
    let getCalls = 0;
    const transport = createRouterTransport((router) =>
      router.service(FirewallService, {
        getApplyStatus: () => {
          getCalls++;
          return { apply: testApply() };
        },
        rollbackFirewall: () =>
          new Promise<{ apply: FirewallApply }>((resolve) => {
            resolveRollback = resolve;
          }),
      }),
    );
    const toast = { success: vi.fn(), error: vi.fn() };
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: ZToast, useValue: toast },
        { provide: StepUp, useValue: { run: <T>(fn: () => Promise<T>) => fn() } },
        { provide: FIREWALL_SETTINGS, useValue: { ...DEFAULT_FIREWALL_SETTINGS, statusPollMs: 40 } },
      ],
    });
    const fixture = TestBed.createComponent(ApplyStatus);
    fixture.componentRef.setInput('applyId', 'apply-1');
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.componentRef.setInput('canWrite', true);
    await settle(fixture);

    find<HTMLButtonElement>(fixture.nativeElement as HTMLElement, '[data-testid="apply-rollback"]').click();
    await settle(fixture, 2);
    fixture.destroy();
    const callsAfterDestroy = getCalls;

    resolveRollback({ apply: testApply({ state: FirewallApplyState.ROLLED_BACK }) });
    await wait(160);
    expect(getCalls).toBe(callsAfterDestroy);
    expect(toast.success).not.toHaveBeenCalled();
  });

  it('ignores a stale rollback completion after applyId changes', async () => {
    let resolveRollback!: (value: { apply: FirewallApply }) => void;
    const transport = createRouterTransport((router) =>
      router.service(FirewallService, {
        getApplyStatus: (req) => ({
          apply: testApply({ id: req.applyId, state: FirewallApplyState.APPLIED }),
        }),
        rollbackFirewall: () =>
          new Promise<{ apply: FirewallApply }>((resolve) => {
            resolveRollback = resolve;
          }),
      }),
    );
    const toast = { success: vi.fn(), error: vi.fn() };
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: ZToast, useValue: toast },
        { provide: StepUp, useValue: { run: <T>(fn: () => Promise<T>) => fn() } },
        { provide: FIREWALL_SETTINGS, useValue: { ...DEFAULT_FIREWALL_SETTINGS, statusPollMs: 500 } },
      ],
    });
    const fixture = TestBed.createComponent(ApplyStatus);
    fixture.componentRef.setInput('applyId', 'apply-1');
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.componentRef.setInput('canWrite', true);
    await settle(fixture);

    find<HTMLButtonElement>(fixture.nativeElement as HTMLElement, '[data-testid="apply-rollback"]').click();
    await settle(fixture, 2);
    fixture.componentRef.setInput('applyId', 'apply-2');
    await settle(fixture);

    resolveRollback({ apply: testApply({ id: 'apply-1', state: FirewallApplyState.ROLLED_BACK }) });
    await settle(fixture);
    expect(find(fixture.nativeElement as HTMLElement, '[data-testid="apply-state"]').textContent).toContain(
      A.zustand['applied'],
    );
    expect(toast.success).not.toHaveBeenCalled();
    fixture.destroy();
  });

  it('ignores a stale rollback rejection after applyId changes', async () => {
    let rejectRollback!: (err: unknown) => void;
    const transport = createRouterTransport((router) =>
      router.service(FirewallService, {
        getApplyStatus: (req) => ({
          apply: testApply({ id: req.applyId, state: FirewallApplyState.APPLIED }),
        }),
        rollbackFirewall: () =>
          new Promise<{ apply: FirewallApply }>((_resolve, reject) => {
            rejectRollback = reject;
          }),
      }),
    );
    const toast = { success: vi.fn(), error: vi.fn() };
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: ZToast, useValue: toast },
        { provide: StepUp, useValue: { run: <T>(fn: () => Promise<T>) => fn() } },
        { provide: FIREWALL_SETTINGS, useValue: { ...DEFAULT_FIREWALL_SETTINGS, statusPollMs: 500 } },
      ],
    });
    const fixture = TestBed.createComponent(ApplyStatus);
    fixture.componentRef.setInput('applyId', 'apply-1');
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.componentRef.setInput('canWrite', true);
    await settle(fixture);

    find<HTMLButtonElement>(fixture.nativeElement as HTMLElement, '[data-testid="apply-rollback"]').click();
    await settle(fixture, 2);
    fixture.componentRef.setInput('applyId', 'apply-2');
    await settle(fixture);

    rejectRollback(new ConnectError('stale error', Code.Unavailable));
    await settle(fixture);
    expect(toast.error).not.toHaveBeenCalled();
    fixture.destroy();
  });
});
