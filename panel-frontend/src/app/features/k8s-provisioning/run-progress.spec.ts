import { TestBed } from '@angular/core/testing';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { ProvRunStatus, type ProvRun } from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { JobState, UpdateService } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { DEFAULT_K8S_PROVISIONING_SETTINGS, K8S_PROVISIONING_SETTINGS } from './k8s-provisioning-settings';
import { ProvisioningApi } from './provisioning-api';
import { RunProgress } from './run-progress';
import { find, settle } from './spec-helpers';
import { testPlan, testRun } from './testing';

interface Options {
  getRunImpl?: (runId: string, signal?: AbortSignal) => Promise<ProvRun>;
  initialRun?: ProvRun;
  canCancel?: boolean;
  closable?: boolean;
  pollMs?: number;
}

function setup(options: Options = {}) {
  const redirect = { sessionExpired: vi.fn() };
  const api = {
    getRun: vi.fn(
      options.getRunImpl ??
        (async () => testRun({ status: ProvRunStatus.SUCCEEDED })),
    ),
  };
  const updatesTransport = createRouterTransport((router) =>
    router.service(UpdateService, {
      watchJob: async function* () {
        yield {
          state: JobState.RUNNING,
          progressPercent: 40,
          message: 'installing',
          line: 'downloading k3s',
        };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      { provide: ProvisioningApi, useValue: api },
      { provide: AuthRedirect, useValue: redirect },
      { provide: CONNECT_TRANSPORT, useValue: updatesTransport },
      {
        provide: K8S_PROVISIONING_SETTINGS,
        useValue: { ...DEFAULT_K8S_PROVISIONING_SETTINGS, runPollMs: options.pollMs ?? 250 },
      },
    ],
  });
  const fixture = TestBed.createComponent(RunProgress);
  fixture.componentRef.setInput('runId', 'run-1');
  if (options.initialRun) {
    fixture.componentRef.setInput('initialRun', options.initialRun);
  }
  fixture.componentRef.setInput('serverNames', new Map([['srv-1', 'cp-1']]));
  fixture.componentRef.setInput('canCancel', options.canCancel ?? false);
  fixture.componentRef.setInput('closable', options.closable ?? true);
  const finished: ProvRun[] = [];
  let closed = 0;
  fixture.componentInstance.finished.subscribe((r) => finished.push(r));
  fixture.componentInstance.closed.subscribe(() => closed++);
  return {
    fixture,
    el: fixture.nativeElement as HTMLElement,
    api,
    redirect,
    finished,
    closed: () => closed,
  };
}

describe('RunProgress', () => {
  it('shows loading text before the first poll completes', () => {
    const { fixture, el } = setup({
      getRunImpl: () => new Promise<ProvRun>(() => undefined),
    });
    fixture.detectChanges();
    expect(el.textContent).toContain('Fortschritt wird geladen');
    fixture.destroy();
  });

  it('shows initial run with batch, failure count, facts, and plan preview, and emits closed', async () => {
    const initial = testRun({
      status: ProvRunStatus.RUNNING,
      currentBatch: 2,
      failures: 1,
      confirmedBy: 'ada',
      startedAt: timestampFromDate(new Date('2026-12-07T12:00:00Z')),
      plan: testPlan({ operation: 'upgrade', batches: 3 }),
    });
    const { fixture, el, closed } = setup({
      initialRun: initial,
      getRunImpl: () => new Promise<ProvRun>(() => undefined),
    });
    fixture.detectChanges();
    expect(find(el, '[data-testid="run-status"]').textContent).toContain('Läuft');
    expect(find(el, '[data-testid="run-batch"]').textContent).toContain('Schritt 2 von 3');
    expect(el.textContent).toContain('1 tolerierte Fehler');
    expect(el.textContent).toContain('ada');
    expect(el.querySelector('[data-testid="plan-preview"]')).not.toBeNull();

    find<HTMLButtonElement>(el, 'button[aria-label="Schließen"]').click();
    expect(closed()).toBe(1);
    fixture.destroy();
  });

  it.each([
    { status: ProvRunStatus.SUCCEEDED, text: 'abgeschlossen', error: '' },
    { status: ProvRunStatus.FAILED, text: 'fehlgeschlagen', error: 'install failed' },
    { status: ProvRunStatus.CANCELED, text: 'abgebrochen', error: 'user canceled' },
    { status: ProvRunStatus.EXPIRED, text: 'nicht rechtzeitig bestätigt', error: '' },
  ])('renders outcome alert and emits finished once for status $status', async ({ status, text, error }) => {
    const finalRun = testRun({
      status,
      error,
      finishedAt: timestampFromDate(new Date('2026-12-07T12:05:00Z')),
    });
    const { fixture, el, finished } = setup({
      getRunImpl: async () => finalRun,
    });
    await settle(fixture);
    expect(find(el, '[data-testid="run-outcome"]').textContent).toContain(text);
    if (error) {
      expect(find(el, '[data-testid="run-outcome"]').textContent).toContain(error);
    }
    expect(finished).toEqual([finalRun]);
  });

  it('embeds JobProgress when the run has a jobId and hides close button when not closable', async () => {
    const { fixture, el } = setup({
      closable: false,
      canCancel: true,
      getRunImpl: async () => testRun({ status: ProvRunStatus.SUCCEEDED, jobId: 'job-9' }),
    });
    await settle(fixture);
    const jobProgress = find(el, '[data-testid="job-progress"]');
    const closeButtons = [...el.querySelectorAll('button[aria-label="Schließen"]')];
    // RunProgress hides its own close button; note embedded JobProgress does not receive [closable].
    expect(closeButtons.every((b) => jobProgress.contains(b))).toBe(true);
  });

  it('shows error alert on permanent poll failure and redirects on unauthenticated', async () => {
    const first = setup({
      getRunImpl: async () => {
        throw new ConnectError('gone', Code.NotFound);
      },
    });
    await settle(first.fixture);
    expect(first.el.textContent).toContain('Der Fortschritt konnte nicht geladen werden.');
    first.fixture.destroy();

    TestBed.resetTestingModule();
    const second = setup({
      getRunImpl: async () => {
        throw new ConnectError('session expired', Code.Unauthenticated);
      },
    });
    await settle(second.fixture);
    expect(second.redirect.sessionExpired).toHaveBeenCalledTimes(1);
    second.fixture.destroy();
  });

  it('aborts the active watch signal on destroy', () => {
    let capturedSignal: AbortSignal | undefined;
    const { fixture } = setup({
      getRunImpl: (_id, signal) => {
        capturedSignal = signal;
        return new Promise<ProvRun>(() => undefined);
      },
    });
    fixture.detectChanges();
    expect(capturedSignal?.aborted).toBe(false);
    fixture.destroy();
    expect(capturedSignal?.aborted).toBe(true);
  });
});
