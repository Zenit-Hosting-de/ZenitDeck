import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  HealthResultSchema,
  RolloutActionSchema,
  RolloutBatchSchema,
  RolloutService,
  RolloutStatus,
  RolloutStepStatus,
  RolloutTargetSchema,
  WatchRolloutResponseSchema,
  type Rollout,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { InstallMode, RebootPolicy } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { ResumeDialog, type ResumeChoice } from './resume-dialog';
import { RolloutDetail } from './rollout-detail';
import { DEFAULT_ROLLOUTS_SETTINGS, ROLLOUTS_SETTINGS } from './rollouts-settings';
import { testRollout, testStep } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.rollouts;

interface SetupOptions {
  role?: Role;
  rollout?: Rollout;
  rollouts?: Record<string, Rollout>;
  confirm?: boolean;
  resumeChoice?: ResumeChoice;
  stepUp?: boolean;
  freshMfaOn?: ('pause' | 'resume' | 'abort')[];
  getError?: ConnectError;
  getHandler?: (id: string, signal: AbortSignal) => Rollout | Promise<Rollout>;
  watchHandler?: (
    id: string,
    signal: AbortSignal,
  ) => AsyncIterable<ReturnType<typeof create<typeof WatchRolloutResponseSchema>>>;
}

async function setup(options: SetupOptions = {}) {
  const calls: string[] = [];
  const signals = new Map<string, AbortSignal[]>();
  const rollout = options.rollout ?? testRollout();
  const byId: Record<string, Rollout> = options.rollouts ?? { [rollout.id]: rollout };
  const verified = new Set<string>();
  const freshMfa = new Set(options.freshMfaOn ?? []);
  let getError = options.getError;

  const trackSignal = (key: string, signal: AbortSignal) => {
    const list = signals.get(key) ?? [];
    list.push(signal);
    signals.set(key, list);
  };

  const maybeFreshMfa = (kind: 'pause' | 'resume' | 'abort') => {
    if (freshMfa.has(kind) && !verified.has(kind)) {
      throw new ConnectError(
        'rollouts that may reboot servers require a fresh second factor',
        Code.PermissionDenied,
      );
    }
  };

  const transport = createRouterTransport((router) =>
    router.service(RolloutService, {
      getRollout: async (req, ctx) => {
        calls.push(`get:${req.rolloutId}`);
        trackSignal(`get:${req.rolloutId}`, ctx.signal);
        if (options.getHandler) {
          return { rollout: await options.getHandler(req.rolloutId, ctx.signal) };
        }
        if (getError) {
          throw getError;
        }
        const found = byId[req.rolloutId];
        if (!found) {
          throw new ConnectError('not found', Code.NotFound);
        }
        return { rollout: found };
      },
      async *watchRollout(req, ctx) {
        calls.push(`watch:${req.rolloutId}`);
        trackSignal(`watch:${req.rolloutId}`, ctx.signal);
        if (options.watchHandler) {
          yield* options.watchHandler(req.rolloutId, ctx.signal);
          return;
        }
        // Keeps the stream open without further changes until aborted.
        await new Promise<void>((_, reject) => {
          ctx.signal.addEventListener('abort', () => reject(new Error('aborted')));
        });
      },
      pauseRollout: (req) => {
        calls.push(`pause:${req.rolloutId}`);
        maybeFreshMfa('pause');
        const current = byId[req.rolloutId] ?? rollout;
        return { rollout: { ...current, status: RolloutStatus.PAUSED, batches: [] } };
      },
      resumeRollout: (req) => {
        calls.push(`resume:${req.rolloutId}:${req.retryFailed}`);
        maybeFreshMfa('resume');
        const current = byId[req.rolloutId] ?? rollout;
        return { rollout: { ...current, status: RolloutStatus.RUNNING, batches: [] } };
      },
      abortRollout: (req) => {
        calls.push(`abort:${req.rolloutId}`);
        maybeFreshMfa('abort');
        const current = byId[req.rolloutId] ?? rollout;
        return { rollout: { ...current, status: RolloutStatus.ABORTED } };
      },
    }),
  );
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = {
    confirm: vi.fn(() => of(options.confirm ?? true)),
    open: vi.fn((component: unknown) => {
      if (component === ResumeDialog) {
        return { closed: of(options.resumeChoice) };
      }
      if (component === StepUpDialog) {
        if (options.stepUp) {
          for (const k of freshMfa) {
            verified.add(k);
          }
        }
        return { closed: of(options.stepUp ?? false) };
      }
      return { closed: of(undefined) };
    }),
  };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
      {
        provide: ROLLOUTS_SETTINGS,
        useValue: {
          ...DEFAULT_ROLLOUTS_SETTINGS,
          watch: { backoffInitialMs: 1000, backoffMaxMs: 5000, pollMs: 5000 },
        },
      },
    ],
  });
  TestBed.inject(SessionStore).set(
    create(UserSchema, { username: 'ada', role: options.role ?? Role.OPERATOR }),
  );
  const fixture = TestBed.createComponent(RolloutDetail);
  fixture.componentRef.setInput('id', rollout.id);
  await settle(fixture);
  return {
    fixture,
    el: fixture.nativeElement as HTMLElement,
    calls,
    signals,
    toast,
    dialog,
    clearGetError: () => {
      getError = undefined;
    },
  };
}

async function settle(fixture: ComponentFixture<unknown>, rounds = 4): Promise<void> {
  for (let i = 0; i < rounds; i++) {
    await new Promise((r) => setTimeout(r, 0));
    fixture.detectChanges();
  }
}

/** Button text without the icon ligature. */
function label(b: HTMLElement): string {
  const copy = b.cloneNode(true) as HTMLElement;
  copy.querySelectorAll('z-icon').forEach((i) => i.remove());
  return copy.textContent?.trim() ?? '';
}
const buttons = (el: HTMLElement) => [...el.querySelectorAll('button')].map(label);
const button = (el: HTMLElement, text: string) =>
  [...el.querySelectorAll('button')].find((b) => b.textContent?.includes(text))!;

describe('RolloutDetail', () => {
  it('shows status, batches and steps', async () => {
    const { el } = await setup();
    expect(el.querySelector('h1')?.textContent).toContain('web angleichen');
    expect(el.querySelector('[data-testid="rollout-status"]')?.textContent).toContain(
      T.status.laeuft,
    );
    expect(el.querySelectorAll('[data-testid="rollout-batch"]').length).toBe(2);
    const steps = [...el.querySelectorAll('[data-testid="rollout-step"]')].map((r) =>
      r.textContent?.replace(/\s+/g, ' '),
    );
    expect(steps[0]).toContain('web-01');
    expect(steps[0]).toContain(T.schritt.erfolgreich);
    expect(steps[1]).toContain('web-02');
    expect(steps[1]).toContain(T.schritt.laeuft);
    expect(el.textContent).toContain(T.batchTitel(2, 2));
    expect(el.textContent).toContain(T.zumCluster);
  });

  it('pauses after confirmation', async () => {
    const { fixture, el, calls, toast } = await setup();
    expect(buttons(el)).toContain(T.pausieren);
    expect(buttons(el)).not.toContain(T.fortsetzen);
    button(el, T.pausieren).click();
    await settle(fixture);
    expect(calls).toContain('pause:ro-1');
    expect(toast.success).toHaveBeenCalledWith(T.pausiert);
    expect(el.querySelector('[data-testid="rollout-status"]')?.textContent).toContain(
      T.status.pausiert,
    );
    // The answer without batches keeps the known ones.
    expect(el.querySelectorAll('[data-testid="rollout-batch"]').length).toBe(2);
    expect(buttons(el)).toContain(T.fortsetzen);
  });

  it('resumes after ResumeDialog confirmation and keeps batches', async () => {
    const rollout = testRollout({ status: RolloutStatus.PAUSED_ON_FAILURE, stepsFailed: 2 });
    const { fixture, el, calls, dialog, toast } = await setup({
      rollout,
      resumeChoice: { retryFailed: true },
    });
    button(el, T.fortsetzen).click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(ResumeDialog, {
      data: { name: 'web angleichen', failedSteps: 2 },
    });
    expect(calls).toContain('resume:ro-1:true');
    expect(toast.success).toHaveBeenCalledWith(T.fortgesetzt);
    expect(el.querySelector('[data-testid="rollout-status"]')?.textContent).toContain(
      T.status.laeuft,
    );
    expect(el.querySelectorAll('[data-testid="rollout-batch"]').length).toBe(2);
  });

  it('does not call pause or resume when dialogs are canceled', async () => {
    const { fixture, el, calls, toast } = await setup({ confirm: false });
    button(el, T.pausieren).click();
    await settle(fixture);
    expect(calls.filter((c) => c.startsWith('pause:'))).toEqual([]);
    expect(toast.success).not.toHaveBeenCalled();

    TestBed.resetTestingModule();
    const paused = await setup({
      rollout: testRollout({ status: RolloutStatus.PAUSED }),
      resumeChoice: undefined,
    });
    button(paused.el, T.fortsetzen).click();
    await settle(paused.fixture);
    expect(paused.calls.filter((c) => c.startsWith('resume:'))).toEqual([]);
    expect(paused.toast.success).not.toHaveBeenCalled();
  });

  it('aborts after a danger confirmation', async () => {
    const { fixture, el, calls, dialog } = await setup();
    button(el, T.abbrechen).click();
    await settle(fixture);
    expect(dialog.confirm).toHaveBeenCalledWith(expect.objectContaining({ danger: true }));
    expect(calls).toContain('abort:ro-1');
  });

  it('retries with step-up MFA and suppresses error toast when step-up is canceled', async () => {
    const rebootRollout = testRollout({
      kind: 'rollout',
      action: create(RolloutActionSchema, { action: { case: 'reboot', value: { delaySeconds: 0 } } }),
    });
    const retried = await setup({
      role: Role.ADMIN,
      rollout: rebootRollout,
      freshMfaOn: ['pause'],
      stepUp: true,
    });
    button(retried.el, T.pausieren).click();
    await settle(retried.fixture, 6);
    expect(retried.dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(retried.calls.filter((c) => c === 'pause:ro-1')).toHaveLength(2);
    expect(retried.toast.success).toHaveBeenCalledWith(T.pausiert);
    expect(retried.toast.error).not.toHaveBeenCalled();

    TestBed.resetTestingModule();
    const canceled = await setup({
      role: Role.ADMIN,
      rollout: rebootRollout,
      freshMfaOn: ['abort'],
      stepUp: false,
    });
    button(canceled.el, T.abbrechen).click();
    await settle(canceled.fixture, 6);
    expect(canceled.dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(canceled.calls.filter((c) => c === 'abort:ro-1')).toHaveLength(1);
    expect(canceled.toast.error).not.toHaveBeenCalled();
    expect(canceled.toast.success).not.toHaveBeenCalled();
    expect(canceled.el.querySelector('[data-testid="rollout-status"]')?.textContent).toContain(
      T.status.laeuft,
    );
  });

  it('hides the controls for read-only users', async () => {
    const { el } = await setup({ role: Role.READONLY });
    expect(buttons(el)).not.toContain(T.pausieren);
    expect(buttons(el)).not.toContain(T.abbrechen);
  });

  it('hides the controls of a reboot rollout for operators and shows them for admins', async () => {
    const reboot = testRollout({
      kind: 'rollout',
      action: create(RolloutActionSchema, { action: { case: 'reboot', value: { delaySeconds: 0 } } }),
    });
    const operator = await setup({ rollout: reboot, role: Role.OPERATOR });
    expect(buttons(operator.el)).not.toContain(T.pausieren);
    expect(buttons(operator.el)).not.toContain(T.abbrechen);

    TestBed.resetTestingModule();
    const installWithReboot = testRollout({
      action: create(RolloutActionSchema, {
        action: {
          case: 'installUpdates',
          value: { mode: InstallMode.ALL, rebootPolicy: RebootPolicy.IF_REQUIRED },
        },
      }),
    });
    const opInstall = await setup({ rollout: installWithReboot, role: Role.OPERATOR });
    expect(buttons(opInstall.el)).not.toContain(T.pausieren);

    TestBed.resetTestingModule();
    const admin = await setup({ rollout: reboot, role: Role.ADMIN });
    expect(buttons(admin.el)).toContain(T.pausieren);
    expect(buttons(admin.el)).toContain(T.abbrechen);

    TestBed.resetTestingModule();
    const readonly = await setup({ rollout: reboot, role: Role.READONLY });
    expect(buttons(readonly.el)).not.toContain(T.pausieren);
    expect(buttons(readonly.el)).not.toContain(T.abbrechen);
  });

  it('shows a loading skeleton before the first response arrives', async () => {
    let resolveLoad!: (rollout: Rollout) => void;
    const { fixture, el } = await setup({
      getHandler: () =>
        new Promise<Rollout>((resolve) => {
          resolveLoad = resolve;
        }),
    });
    expect(el.querySelector(`[aria-label="${T.laedt}"]`)).not.toBeNull();
    expect(el.querySelector('[data-testid="rollout-live"]')?.textContent).toContain(T.live.verbinde);
    resolveLoad(testRollout());
    await settle(fixture);
    expect(el.querySelector(`[aria-label="${T.laedt}"]`)).toBeNull();
    expect(el.querySelector('h1')?.textContent).toContain('web angleichen');
  });

  it('shows load error with retry and recovers on retry', async () => {
    const { fixture, el, clearGetError } = await setup({
      getError: new ConnectError('gone', Code.NotFound),
    });
    expect(el.textContent).toContain(T.ladeFehlerDetail);
    expect(el.textContent).toContain(T.fehler.nichtGefunden);
    expect(el.querySelector('[data-testid="rollout-live"]')?.textContent).toContain(T.live.fehler);

    clearGetError();
    button(el, T.erneutLaden).click();
    await settle(fixture);
    expect(el.textContent).not.toContain(T.ladeFehlerDetail);
    expect(el.querySelector('h1')?.textContent).toContain('web angleichen');
  });

  it('explains a stop on failure, rollout errors, warnings, empty batches, and step health', async () => {
    const paused = await setup({
      rollout: testRollout({ status: RolloutStatus.PAUSED_ON_FAILURE, stepsFailed: 1 }),
    });
    expect(paused.el.textContent).toContain(T.angehaltenTitel);
    expect(buttons(paused.el)).toContain(T.fortsetzen);

    TestBed.resetTestingModule();
    const errored = await setup({
      rollout: testRollout({
        name: '',
        clusterId: '',
        target: create(RolloutTargetSchema, {
          target: { case: 'servers', value: { serverIds: ['srv-1'] } },
        }),
        status: RolloutStatus.FAILED,
        error: 'apt exit 100',
        totalBatches: 0,
        batches: [],
      }),
    });
    expect(errored.el.querySelector('h1')?.textContent).toContain(T.ohneName('ro-1'));
    expect(errored.el.textContent).not.toContain(T.zumCluster);
    expect(errored.el.textContent).toContain(T.fehlerTitel);
    expect(errored.el.textContent).toContain('apt exit 100');
    expect(errored.el.textContent).toContain(T.keineBatches);
    expect(errored.el.querySelector('[data-testid="rollout-live"]')?.textContent).toContain(
      T.live.beendet,
    );

    TestBed.resetTestingModule();
    const warned = await setup({
      rollout: testRollout({
        warnings: ['1 server in maintenance'],
        batches: [
          create(RolloutBatchSchema, { index: 0, steps: [] }),
          create(RolloutBatchSchema, {
            index: 1,
            steps: [
              testStep({
                id: 's-bad',
                status: RolloutStepStatus.FAILED,
                error: 'service failed',
                childJobId: 'job-123456789',
                health: create(HealthResultSchema, { healthy: false, reasons: ['nginx inactive'] }),
              }),
              testStep({
                id: 's-none',
                index: 1,
                status: RolloutStepStatus.PENDING,
                health: undefined,
                startedAt: undefined,
                finishedAt: undefined,
                message: '',
              }),
            ],
          }),
        ],
      }),
    });
    expect(warned.el.textContent).toContain(T.warnungenTitel);
    expect(warned.el.textContent).toContain('1 server in maintenance');
    expect(warned.el.textContent).toContain(T.keineSchritte);
    expect(warned.el.textContent).toContain(T.ungesund);
    expect(warned.el.textContent).toContain(T.nichtGeprueft);
    expect(warned.el.textContent).toContain(T.auftrag('job-123456789'));
    expect(warned.el.querySelector('[aria-label*="nginx inactive"]')).not.toBeNull();
  });

  it('switches live mode to polling when WatchRollout is unimplemented', async () => {
    const { el } = await setup({
      // eslint-disable-next-line require-yield
      async *watchHandler() {
        throw new ConnectError('no streaming', Code.Unimplemented);
      },
    });
    expect(el.querySelector('[data-testid="rollout-live"]')?.textContent).toContain(T.live.abfrage);
  });

  it('switches watches when the route id input changes and cleans up on destroy', async () => {
    const { fixture, el, signals } = await setup({
      rollouts: {
        'ro-1': testRollout({ id: 'ro-1', name: 'Erster Rollout' }),
        'ro-2': testRollout({ id: 'ro-2', name: 'Zweiter Rollout' }),
      },
    });
    expect(el.querySelector('h1')?.textContent).toContain('Erster Rollout');
    const firstWatchSignal = signals.get('watch:ro-1')?.[0];
    expect(firstWatchSignal?.aborted).toBe(false);

    fixture.componentRef.setInput('id', 'ro-2');
    await settle(fixture);
    expect(firstWatchSignal?.aborted).toBe(true);
    expect(el.querySelector('h1')?.textContent).toContain('Zweiter Rollout');

    const secondWatchSignal = signals.get('watch:ro-2')?.[0];
    expect(secondWatchSignal?.aborted).toBe(false);

    fixture.destroy();
    expect(secondWatchSignal?.aborted).toBe(true);
  });
});
