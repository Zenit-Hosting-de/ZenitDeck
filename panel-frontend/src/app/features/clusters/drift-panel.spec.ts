import { TestBed } from '@angular/core/testing';
import { Router, provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import {
  LogicalClusterService,
  RolloutSchema,
  type ConfigItem,
  type DriftEntry,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import {
  JobEventKind,
  JobEventSchema,
  JobSchema,
  JobState,
  type Job,
  type JobEvent,
} from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { TEXTE } from '../../i18n/texte';
import { UpdatesApi, type WatchOptions } from '../updates/updates-api';
import { DEFAULT_UPDATES_SETTINGS, UPDATES_SETTINGS } from '../updates/updates-settings';
import { DriftPanel } from './drift-panel';
import { ReconcileDialog } from './reconcile-dialog';
import { buttonByText, label, settle } from './spec-helpers';
import { testDrift, testItem } from './testing';

const D = TEXTE.cluster.drift;

interface DriftSetupOptions {
  clusterId?: string;
  items?: readonly ConfigItem[];
  canWrite?: boolean;
  entries?: readonly DriftEntry[];
  inSync?: number;
  outOfSync?: number;
  errors?: number;
  unchecked?: number;
  reportError?: boolean;
  checkDrift?: (clusterId: string) => Promise<string> | string;
  reconcileResult?: ReturnType<typeof create<typeof RolloutSchema>> | undefined;
  jobEvents?: JobEvent[];
  jobResult?: Job;
  holdStream?: boolean;
}

function createEventStream(
  events: readonly JobEvent[],
  hold: boolean,
  onSignal?: (signal: AbortSignal) => void,
) {
  return (_jobId: string, _afterSeq: bigint, options?: WatchOptions): AsyncIterable<JobEvent> => {
    if (options?.signal) {
      onSignal?.(options.signal);
    }
    return {
      async *[Symbol.asyncIterator]() {
        options?.onOpen?.();
        for (const ev of events) {
          yield ev;
        }
        if (hold) {
          await new Promise<void>((_, reject) => {
            options?.signal?.addEventListener('abort', () => reject(new Error('aborted')), { once: true });
          });
        }
      },
    };
  };
}

async function setup(opts: DriftSetupOptions = {}) {
  const reportCalls: string[] = [];
  const checkCalls: string[] = [];
  const abortedSignals: AbortSignal[] = [];
  let reportError = opts.reportError ?? false;
  let currentEntries = opts.entries ?? [
    testDrift(),
    testDrift({
      serverId: 'srv-2',
      serverName: 'web-02',
      itemId: 'i1',
      itemName: 'kernel',
      inSync: false,
      stale: true,
      diffs: [{ path: 'values.vm.swappiness', expected: '10', actual: '' }],
      checkedAt: undefined,
    }),
    testDrift({
      serverId: 'srv-3',
      serverName: 'web-03',
      itemId: 'i1',
      itemName: 'kernel',
      inSync: false,
      error: 'agent offline',
    }),
  ];

  const transport = createRouterTransport((router) =>
    router.service(LogicalClusterService, {
      getDriftReport: (req) => {
        reportCalls.push(req.clusterId);
        if (reportError) {
          throw new ConnectError('report unavailable', Code.Unavailable);
        }
        return {
          entries: [...currentEntries],
          inSync: opts.inSync ?? 1,
          outOfSync: opts.outOfSync ?? 1,
          errors: opts.errors ?? 1,
          unchecked: opts.unchecked ?? 0,
        };
      },
      checkDrift: async (req) => {
        checkCalls.push(req.clusterId);
        if (opts.checkDrift) {
          return { jobId: await opts.checkDrift(req.clusterId) };
        }
        return { jobId: 'job-1' };
      },
    }),
  );

  const updatesApi = {
    getJob: vi.fn(async (jobId: string) => opts.jobResult ?? create(JobSchema, { id: jobId, state: JobState.RUNNING })),
    watchJob: vi.fn(
      createEventStream(opts.jobEvents ?? [], opts.holdStream ?? false, (s) => abortedSignals.push(s)),
    ),
  };
  const dialog = { open: vi.fn(() => ({ closed: of(opts.reconcileResult) })) };
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn() };

  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: UpdatesApi, useValue: updatesApi },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      {
        provide: UPDATES_SETTINGS,
        useValue: {
          ...DEFAULT_UPDATES_SETTINGS,
          jobs: { ...DEFAULT_UPDATES_SETTINGS.jobs, watchBackoffInitialMs: 5, watchBackoffMaxMs: 10 },
        },
      },
    ],
  });

  const fixture = TestBed.createComponent(DriftPanel);
  fixture.componentRef.setInput('clusterId', opts.clusterId ?? 'c1');
  fixture.componentRef.setInput('clusterName', 'web');
  fixture.componentRef.setInput('items', opts.items ?? [testItem()]);
  fixture.componentRef.setInput('canWrite', opts.canWrite ?? true);
  const changed = vi.fn();
  fixture.componentInstance.changed.subscribe(changed);
  await settle(fixture, 6);

  const el = fixture.nativeElement as HTMLElement;
  const rows = () => [...el.querySelectorAll('[data-testid="drift-row"]')].map((r) => r.textContent?.replace(/\s+/g, ' ').trim() ?? '');
  const setEntries = (entries: readonly DriftEntry[]) => {
    currentEntries = entries;
  };
  const setReportError = (value: boolean) => {
    reportError = value;
  };
  return {
    fixture,
    el,
    rows,
    reportCalls,
    checkCalls,
    abortedSignals,
    updatesApi,
    dialog,
    toast,
    changed,
    setEntries,
    setReportError,
  };
}

describe('DriftPanel', () => {
  it('renders summary, ordered rows, diffs, stale badge, error text, and missing timestamp', async () => {
    const { el, rows } = await setup();
    expect(el.querySelector('[data-testid="drift-summary"]')?.textContent?.trim()).toBe(
      D.zusammenfassung(1, 1, 1, 0),
    );
    const list = rows();
    expect(list).toHaveLength(3);
    expect(list[0]).toContain('web-03');
    expect(list[0]).toContain('agent offline');
    expect(list[1]).toContain('web-02');
    expect(list[1]).toContain(D.veraltet);
    expect(list[1]).toContain('values.vm.swappiness');
    expect(list[1]).toContain(D.leer);
    expect(list[1]).toContain('–');
    expect(list[2]).toContain('web-01');
    expect(list[2]).toContain(D.synchron);
  });

  it('filters rows with segment controls and resets from filtered empty state', async () => {
    const { el, fixture, rows, setEntries } = await setup({
      entries: [testDrift()],
      inSync: 1,
      outOfSync: 0,
      errors: 0,
    });
    expect(rows()).toHaveLength(1);

    buttonByText(el, D.ansicht.abweichung).click();
    await settle(fixture);
    expect(rows()).toHaveLength(0);
    expect(el.textContent).toContain(D.keinTrefferTitel);

    buttonByText(el, D.alleZeigen).click();
    await settle(fixture);
    expect(rows()).toHaveLength(1);

    setEntries([]);
    el.querySelector<HTMLButtonElement>(`[aria-label="${D.titel}"]`)!.click();
    await settle(fixture);
    expect(el.textContent).toContain(D.leerTitel);
  });

  it('shows load error alert and retries on click', async () => {
    const { el, fixture, reportCalls, setReportError, rows } = await setup({ reportError: true });
    expect(el.textContent).toContain(D.ladeFehler);
    expect(reportCalls).toHaveLength(1);

    setReportError(false);
    buttonByText(el, TEXTE.cluster.erneutLaden).click();
    await settle(fixture, 6);
    expect(reportCalls).toHaveLength(2);
    expect(el.textContent).not.toContain(D.ladeFehler);
    expect(rows()).toHaveLength(3);
  });

  it('hides write actions for viewers and disables them when no items exist', async () => {
    const viewer = await setup({ canWrite: false, items: [] });
    expect(viewer.el.querySelector('[data-testid="drift-check"]')).toBeNull();
    expect(viewer.el.querySelector('[data-testid="drift-reconcile"]')).toBeNull();
    expect(viewer.el.textContent).not.toContain(D.keineElemente);

    TestBed.resetTestingModule();
    const writer = await setup({ canWrite: true, items: [] });
    expect(writer.el.querySelector<HTMLButtonElement>('[data-testid="drift-check"]')!.disabled).toBe(true);
    expect(writer.el.querySelector<HTMLButtonElement>('[data-testid="drift-reconcile"]')!.disabled).toBe(true);
    expect(writer.el.textContent).toContain(D.keineElemente);
  });

  it('runs a drift check job to completion, updates report, and emits changed', async () => {
    const events = [
      create(JobEventSchema, {
        seq: 1n,
        kind: JobEventKind.PROGRESS,
        state: JobState.RUNNING,
        percent: 50,
        message: 'Checking nodes',
      }),
      create(JobEventSchema, {
        seq: 2n,
        kind: JobEventKind.STATE,
        state: JobState.SUCCEEDED,
      }),
    ];
    const { el, fixture, checkCalls, reportCalls, toast, changed } = await setup({
      jobEvents: events,
      jobResult: create(JobSchema, { id: 'job-1', state: JobState.SUCCEEDED }),
    });
    const beforeReports = reportCalls.length;
    el.querySelector<HTMLButtonElement>('[data-testid="drift-check"]')!.click();
    await settle(fixture, 8);

    expect(checkCalls).toEqual(['c1']);
    expect(toast.info).toHaveBeenCalledWith(D.gestartet);
    expect(toast.success).toHaveBeenCalledWith(D.pruefungFertig);
    expect(changed).toHaveBeenCalledTimes(1);
    expect(reportCalls.length).toBeGreaterThan(beforeReports);
  });

  it('shows running progress and aborts active job watch on destroy', async () => {
    const events = [
      create(JobEventSchema, {
        seq: 1n,
        kind: JobEventKind.PROGRESS,
        state: JobState.RUNNING,
        percent: 42,
        message: 'web-01',
      }),
    ];
    const { el, fixture, checkCalls, abortedSignals } = await setup({
      jobEvents: events,
      holdStream: true,
    });
    const btn = el.querySelector<HTMLButtonElement>('[data-testid="drift-check"]')!;
    btn.click();
    await settle(fixture, 6);
    expect(el.querySelector('[data-testid="drift-progress"]')?.textContent?.trim()).toBe(
      D.pruefungFortschritt(42, 'web-01'),
    );

    // Duplicate click while checking is suppressed.
    await fixture.componentInstance.check();
    expect(checkCalls).toHaveLength(1);

    fixture.destroy();
    expect(abortedSignals[0]?.aborted).toBe(true);
  });

  it('shows fallback progress text when percent is unknown', async () => {
    const { el, fixture } = await setup({
      holdStream: true,
      jobResult: create(JobSchema, { id: 'job-1', state: JobState.RUNNING, percent: -1 }),
    });
    await fixture.componentInstance.check();
    await settle(fixture, 4);
    expect(el.querySelector('[data-testid="drift-progress"]')?.textContent?.trim()).toBe(D.pruefungLaeuft);
    fixture.destroy();
  });

  it.each([
    { name: 'with error message', error: 'timeout', message: '', want: `${D.pruefungFehler} timeout` },
    { name: 'without error message', error: '', message: '', want: D.pruefungFehler },
  ])('toasts error when drift check job fails $name', async ({ error, message, want }) => {
    const { fixture, toast, changed } = await setup({
      jobEvents: [create(JobEventSchema, { seq: 1n, kind: JobEventKind.STATE, state: JobState.FAILED, message })],
      jobResult: create(JobSchema, { id: 'job-1', state: JobState.FAILED, error, lastMessage: message }),
    });
    await fixture.componentInstance.check();
    await settle(fixture, 8);
    expect(toast.error).toHaveBeenCalledWith(want);
    expect(changed).toHaveBeenCalledTimes(1);
  });

  it('toasts error when checkDrift RPC fails', async () => {
    const { fixture, toast, updatesApi } = await setup({
      checkDrift: () => {
        throw new ConnectError('rate limited', Code.ResourceExhausted);
      },
    });
    await fixture.componentInstance.check();
    await settle(fixture);
    expect(toast.error).toHaveBeenCalledWith(expect.any(String), { title: D.aktionFehlerTitel });
    expect(updatesApi.watchJob).not.toHaveBeenCalled();
  });

  it('opens ReconcileDialog, navigates on rollout start, and ignores cancel', async () => {
    const navigate = vi.fn().mockResolvedValue(true);
    const items = [testItem()];
    const rollout = create(RolloutSchema, { id: 'roll-99' });
    const started = await setup({ items, reconcileResult: rollout });
    vi.spyOn(TestBed.inject(Router), 'navigate').mockImplementation(navigate);

    buttonByText(started.el, D.angleichen).click();
    await settle(started.fixture);
    expect(started.dialog.open).toHaveBeenCalledWith(ReconcileDialog, {
      data: { clusterId: 'c1', clusterName: 'web', items, hasDrift: true },
    });
    expect(started.toast.success).toHaveBeenCalledWith(TEXTE.cluster.angleichenDialog.gestartet);
    expect(navigate).toHaveBeenCalledWith(['/rollouts', 'roll-99']);

    TestBed.resetTestingModule();
    const cancelled = await setup({ items, reconcileResult: undefined });
    const navCancelled = vi.spyOn(TestBed.inject(Router), 'navigate').mockResolvedValue(true);
    expect(label(buttonByText(cancelled.el, D.angleichen))).toBe(D.angleichen);
    buttonByText(cancelled.el, D.angleichen).click();
    await settle(cancelled.fixture);
    expect(cancelled.toast.success).not.toHaveBeenCalled();
    expect(navCancelled).not.toHaveBeenCalled();
  });

  it('reloads drift report when clusterId input changes', async () => {
    const { fixture, reportCalls } = await setup({ clusterId: 'c1' });
    expect(reportCalls).toEqual(['c1']);
    fixture.componentRef.setInput('clusterId', 'c2');
    await settle(fixture, 6);
    expect(reportCalls).toEqual(['c1', 'c2']);
  });
});
