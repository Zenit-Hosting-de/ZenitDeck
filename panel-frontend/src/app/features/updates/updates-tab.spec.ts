import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { ServerSchema, ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import {
  InstallMode,
  JobEventKind,
  JobState,
  RebootPolicy,
  UpdateService,
  UpgradeStatus,
  UpgradeSummarySchema,
  type ServerUpdates,
} from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { CapabilitiesSchema, InventorySchema } from '../../../gen/zenitdeck/agent/v1/agent_pb';
import { InstallDialog, type InstallChoice } from './install-dialog';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { DEFAULT_UPDATES_SETTINGS, UPDATES_SETTINGS } from './updates-settings';
import { UpdatesTab } from './updates-tab';
import { testEvent, testJob, testServerUpdates } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.updates;
const FRESH = new ConnectError(
  'fresh second factor required: verify your TOTP code again',
  Code.PermissionDenied,
);

interface Setup {
  canWrite?: boolean;
  isAdmin?: boolean;
  state?: ServerUpdates;
  listError?: ConnectError;
  refreshError?: ConnectError;
  installError?: ConnectError;
  rebootErrors?: ConnectError[];
  installChoice?: InstallChoice;
  totp?: boolean;
  confirm?: boolean;
  /** Capability "packages" the agent announced; undefined: never connected. */
  packages?: boolean;
  tabRefreshMs?: number;
  activeJobPollMs?: number;
  jobState?: JobState;
  searchMaxLength?: number;
}

async function setup(options: Setup = {}) {
  const calls: Record<string, unknown>[] = [];
  const rebootErrors = [...(options.rebootErrors ?? [])];
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = {
    confirm: vi.fn(() => of(options.confirm ?? true)),
    open: vi.fn((component: unknown) => ({
      closed: of(component === StepUpDialog ? (options.totp ?? true) : options.installChoice),
    })),
  };
  const transport = createRouterTransport((router) => {
    router.service(UpdateService, {
      listUpdates: (req) => {
        calls.push({ list: req.serverIds });
        if (options.listError) {
          throw options.listError;
        }
        return { servers: [options.state ?? testServerUpdates()] };
      },
      refreshUpdates: (req) => {
        calls.push({ refresh: req.serverId });
        if (options.refreshError) {
          throw options.refreshError;
        }
        return { jobId: 'job-r' };
      },
      installUpdates: (req) => {
        calls.push({
          install: req.serverId,
          mode: req.mode,
          names: req.names,
          policy: req.rebootPolicy,
        });
        if (options.installError) {
          throw options.installError;
        }
        return { jobId: 'job-i' };
      },
      rebootServer: (req) => {
        calls.push({ reboot: req.serverId, name: req.confirmName });
        const err = rebootErrors.shift();
        if (err) {
          throw err;
        }
        return { jobId: 'job-b' };
      },
      listJobs: (req) => {
        calls.push({ jobs: req.serverId, size: req.pageSize });
        return {
          jobs: [
            testJob({
              id: 'job-old',
              kind: 'updates.install',
              state: options.jobState ?? JobState.SUCCEEDED,
            }),
          ],
        };
      },
      getJob: (req) => ({ job: testJob({ id: req.jobId, kind: 'updates.refresh' }) }),
      cancelJob: (req) => ({ job: testJob({ id: req.jobId, state: JobState.CANCELED }) }),
      async *watchJob(req) {
        calls.push({ watch: req.jobId });
        yield testEvent(1, {
          jobId: req.jobId,
          kind: JobEventKind.PROGRESS,
          message: 'apt-get update',
          percent: 50,
        });
        yield testEvent(2, {
          jobId: req.jobId,
          kind: JobEventKind.STATE,
          state: JobState.SUCCEEDED,
          message: '',
        });
      },
    });
    router.service(ServerService, {
      getServer: (req) => ({
        server: create(ServerSchema, {
          id: req.id,
          name: 'web-01',
          inventory: create(InventorySchema, { kernel: '6.1.0-18-amd64' }),
          capabilities:
            options.packages === undefined
              ? undefined
              : create(CapabilitiesSchema, { packages: options.packages }),
        }),
      }),
    });
  });
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
      {
        provide: UPDATES_SETTINGS,
        useValue: {
          ...DEFAULT_UPDATES_SETTINGS,
          tabRefreshMs: options.tabRefreshMs ?? 0,
          searchMaxLength: options.searchMaxLength ?? DEFAULT_UPDATES_SETTINGS.searchMaxLength,
          jobs: {
            ...DEFAULT_UPDATES_SETTINGS.jobs,
            activeJobPollMs: options.activeJobPollMs ?? 0,
          },
        },
      },
    ],
  });
  const fixture = TestBed.createComponent(UpdatesTab);
  fixture.componentRef.setInput('serverId', 'srv-1');
  fixture.componentRef.setInput('canWrite', options.canWrite ?? true);
  fixture.componentRef.setInput('isAdmin', options.isAdmin ?? true);
  await settle(fixture);
  return { fixture, el: fixture.nativeElement as HTMLElement, calls, toast, dialog };
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 3; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

const rowNames = (el: HTMLElement) =>
  [...el.querySelectorAll('[data-testid="package-name"]')].map((n) => n.textContent?.trim());
const button = (el: HTMLElement, text: string) =>
  [...el.querySelectorAll('button')].find((b) => b.textContent?.trim() === text);

describe('UpdatesTab', () => {
  describe('capability "packages"', () => {
    const cases: { name: string; packages?: boolean; loads: boolean }[] = [
      { name: 'enabled', packages: true, loads: true },
      { name: 'disabled by the agent policy', packages: false, loads: false },
      { name: 'unknown (agent never connected)', loads: true },
    ];
    for (const c of cases) {
      it(c.name, async () => {
        const { el, fixture, calls } = await setup({
          packages: c.packages,
          state: testServerUpdates({ rebootRequired: true }),
        });
        const policy = el.querySelector('[data-testid="updates-policy"]');
        const actions = ['refresh', 'install', 'reboot'].map((a) =>
          el.querySelector(`[data-testid="action-${a}"]`),
        );
        if (c.loads) {
          expect(calls).toContainEqual({ list: ['srv-1'] });
          expect(calls).toContainEqual({
            jobs: 'srv-1',
            size: DEFAULT_UPDATES_SETTINGS.jobs.recentJobs,
          });
          expect(policy).toBeNull();
          expect(actions.every((a) => a !== null)).toBe(true);
          expect(rowNames(el)).toHaveLength(3);
          return;
        }
        expect(policy?.textContent).toContain(T.deaktiviertTitel);
        expect(policy?.textContent).toContain('policy.packages');
        expect(actions.every((a) => a === null)).toBe(true);
        expect(el.querySelector('[data-testid="reboot-alert"]')).toBeNull();
        expect(el.querySelector('table')).toBeNull();
        // Only the agent panel stays: agent self-updates are not a packages action.
        const buttons = [...el.querySelectorAll('button')].map((b) => b.dataset['testid']);
        expect(buttons).toEqual(['action-agent-update']);
        (fixture.componentInstance as unknown as { reload: () => void }).reload();
        await settle(fixture);
        expect(calls).toEqual([]);
      });
    }
  });

  it('lists the updates, security first, with counts and refresh time', async () => {
    const { el, calls } = await setup();
    expect(rowNames(el)).toEqual(['linux-image-amd64', 'openssl', 'curl']);
    const rows = el.querySelectorAll('[data-testid="update-row"]');
    expect(rows[0].textContent).toContain(T.sicherheit);
    expect(rows[0].textContent).toContain(T.schweregrad('critical'));
    expect(rows[2].textContent).toContain(T.normal);
    expect(rows[1].querySelector('[aria-label="von 3.0.11-1 auf 3.0.13-1"]')).not.toBeNull();
    const metrics = el.querySelector('z-metrics')!.textContent!;
    expect(metrics).toContain(T.zaehler.gesamt);
    expect(metrics).toContain('3');
    expect(el.querySelector('[data-testid="refreshed-at"]')?.textContent).toContain(
      'Stand: 07.12.2026',
    );
    expect(el.querySelector('[data-testid="reboot-alert"]')).toBeNull();
    expect(calls).toContainEqual({ list: ['srv-1'] });
    expect(calls).toContainEqual({ jobs: 'srv-1', size: DEFAULT_UPDATES_SETTINGS.jobs.recentJobs });
    expect(el.querySelectorAll('[data-testid="job-row"]')).toHaveLength(1);
  });

  it('filters security updates', async () => {
    const { fixture, el } = await setup();
    button(el, T.ansicht.sicherheit)!.click();
    await settle(fixture);
    expect(rowNames(el)).toEqual(['linux-image-amd64', 'openssl']);
    expect(el.querySelector('[data-testid="updates-count"]')?.textContent).toContain(
      '2 von 3 Updates',
    );
  });

  it('shows a pending reboot with reasons and the running kernel', async () => {
    const { el } = await setup({
      state: testServerUpdates({
        rebootRequired: true,
        rebootReasons: ['linux-image-6.1.0-20-amd64'],
      }),
    });
    const alert = el.querySelector('[data-testid="reboot-alert"]')!;
    expect(alert.textContent).toContain(T.neustartTitel);
    expect(alert.textContent).toContain('linux-image-6.1.0-20-amd64');
    expect(alert.textContent).toContain(T.laufenderKernel('6.1.0-18-amd64'));
    expect(alert.querySelector('button')?.textContent).toContain(T.neustarten);
  });

  it('hides actions and selection for read-only users', async () => {
    const { el } = await setup({ canWrite: false, isAdmin: false });
    for (const action of ['refresh', 'install', 'reboot']) {
      expect(el.querySelector(`[data-testid="action-${action}"]`)).toBeNull();
    }
    expect(el.querySelector('z-checkbox')).toBeNull();
  });

  it('shows a load error', async () => {
    const { el } = await setup({ listError: new ConnectError('agent gone', Code.Unavailable) });
    expect(el.textContent).toContain(T.ladeFehlerTitel);
    expect(el.textContent).toContain(T.fehler.offline);
  });

  it('refreshes and follows the job to the end', async () => {
    const { fixture, el, calls, toast } = await setup();
    await (fixture.componentInstance as UpdatesTab).refresh();
    await settle(fixture);
    await vi.waitFor(async () => {
      await settle(fixture);
      expect(el.querySelector('[data-testid="job-state"]')?.textContent).toContain(
        T.auftragZustaende.erfolgreich,
      );
    });
    expect(calls).toContainEqual({ refresh: 'srv-1' });
    expect(calls).toContainEqual({ watch: 'job-r' });
    expect(toast.success).toHaveBeenCalledWith(T.aktualisierenGestartet);
    const lines = [...el.querySelectorAll('[data-testid="log-line"]')].map((l) => l.textContent);
    expect(lines[0]).toContain('apt-get update (50 %)');
    // The finished job reloads the state.
    expect(calls.filter((c) => 'list' in c).length).toBeGreaterThan(1);
  });

  it('installs the selected packages', async () => {
    const choice: InstallChoice = {
      mode: InstallMode.NAMES,
      names: ['openssl'],
      autoremove: false,
      rebootPolicy: RebootPolicy.NEVER,
    };
    const { fixture, el, calls, dialog } = await setup({ installChoice: choice });
    const box = el.querySelector<HTMLInputElement>('input[aria-label="openssl auswählen"]')!;
    box.click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="updates-selected"]')?.textContent).toContain(
      '1 Paket ausgewählt',
    );
    await (fixture.componentInstance as UpdatesTab).install();
    expect(dialog.open).toHaveBeenCalledWith(InstallDialog, {
      data: expect.objectContaining({
        serverName: 'web-01',
        total: 3,
        security: 2,
        selectedNames: ['openssl'],
        canReboot: true,
      }),
    });
    expect(calls).toContainEqual({
      install: 'srv-1',
      mode: InstallMode.NAMES,
      names: ['openssl'],
      policy: RebootPolicy.NEVER,
    });
  });

  it('does nothing when the install dialog is dismissed', async () => {
    const { fixture, calls } = await setup({ installChoice: undefined });
    await (fixture.componentInstance as UpdatesTab).install();
    expect(calls.some((c) => 'install' in c)).toBe(false);
  });

  it('reboots after the typed name and a fresh second factor', async () => {
    const { fixture, calls, dialog, toast } = await setup({ rebootErrors: [FRESH] });
    await (fixture.componentInstance as UpdatesTab).reboot();
    expect(dialog.confirm).toHaveBeenCalledWith(
      expect.objectContaining({
        requireText: 'web-01',
        danger: true,
        requireLabel: T.rebootDialog.feld,
      }),
    );
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(calls.filter((c) => 'reboot' in c)).toEqual([
      { reboot: 'srv-1', name: 'web-01' },
      { reboot: 'srv-1', name: 'web-01' },
    ]);
    expect(toast.success).toHaveBeenCalledWith(T.rebootGestartet);
  });

  it('reports a canceled second factor', async () => {
    const { fixture, calls, toast } = await setup({ rebootErrors: [FRESH], totp: false });
    await (fixture.componentInstance as UpdatesTab).reboot();
    expect(calls.filter((c) => 'reboot' in c)).toHaveLength(1);
    expect(toast.error).toHaveBeenCalledWith(T.fehler.zweiterFaktor, { title: T.rebootFehler });
  });

  it('does not reboot without confirmation', async () => {
    const { fixture, calls } = await setup({ confirm: false });
    await (fixture.componentInstance as UpdatesTab).reboot();
    expect(calls.some((c) => 'reboot' in c)).toBe(false);
  });

  it('pauses both polling timers while hidden and resumes immediately when visible', async () => {
    let visibilityState: DocumentVisibilityState = 'visible';
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => visibilityState,
    });
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    try {
      const { fixture, calls } = await setup({
        tabRefreshMs: 2500,
        activeJobPollMs: 1000,
        jobState: JobState.RUNNING,
      });
      const listCalls = () => calls.filter((c) => 'list' in c).length;
      const jobCalls = () => calls.filter((c) => 'jobs' in c).length;
      expect(listCalls()).toBe(1);
      expect(jobCalls()).toBe(1);

      await vi.advanceTimersByTimeAsync(1000);
      await settle(fixture);
      expect(listCalls()).toBe(1);
      expect(jobCalls()).toBe(2);

      // Fires active job poll at 2000ms and tab refresh (both list and jobs) at 2500ms.
      await vi.advanceTimersByTimeAsync(1500);
      await settle(fixture);
      expect(listCalls()).toBe(2);
      expect(jobCalls()).toBe(4);

      visibilityState = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.advanceTimersByTimeAsync(5000);
      await settle(fixture);
      expect(listCalls()).toBe(2);
      expect(jobCalls()).toBe(4);

      // Becoming visible triggers reload() once without a duplicate activeJobPollMs jobs reload.
      visibilityState = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      await settle(fixture);
      expect(listCalls()).toBe(3);
      expect(jobCalls()).toBe(5);

      fixture.destroy();
      await vi.advanceTimersByTimeAsync(5000);
      visibilityState = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      visibilityState = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      expect(listCalls()).toBe(3);
      expect(jobCalls()).toBe(5);
    } finally {
      vi.useRealTimers();
      if (descriptor) {
        Object.defineProperty(document, 'visibilityState', descriptor);
      } else {
        delete (document as { visibilityState?: DocumentVisibilityState }).visibilityState;
      }
    }
  });

  it('hides reboot for operators and passes canReboot=false to InstallDialog', async () => {
    const choice: InstallChoice = {
      mode: InstallMode.ALL,
      names: [],
      autoremove: false,
      rebootPolicy: RebootPolicy.NEVER,
      scheduleAt: new Date(2026, 11, 20, 3, 0),
    };
    const { fixture, el, dialog, toast } = await setup({
      canWrite: true,
      isAdmin: false,
      installChoice: choice,
    });
    expect(el.querySelector('[data-testid="action-refresh"]')).not.toBeNull();
    expect(el.querySelector('[data-testid="action-install"]')).not.toBeNull();
    expect(el.querySelector('[data-testid="action-reboot"]')).toBeNull();

    await fixture.componentInstance.install();
    expect(dialog.open).toHaveBeenCalledWith(InstallDialog, {
      data: expect.objectContaining({ canReboot: false }),
    });
    expect(toast.success).toHaveBeenCalledWith(expect.stringContaining('geplant'));
  });

  it('reports refresh and install errors including Step-Up cancel', async () => {
    const refreshErr = await setup({ refreshError: new ConnectError('down', Code.Unavailable) });
    await refreshErr.fixture.componentInstance.refresh();
    expect(refreshErr.toast.error).toHaveBeenCalledWith(T.fehler.offline, {
      title: T.ladeFehlerTitel,
    });
    refreshErr.fixture.destroy();
    TestBed.resetTestingModule();

    const installCancel = await setup({
      installChoice: {
        mode: InstallMode.ALL,
        names: [],
        autoremove: false,
        rebootPolicy: RebootPolicy.IF_REQUIRED,
      },
      installError: FRESH,
      totp: false,
    });
    await installCancel.fixture.componentInstance.install();
    expect(installCancel.toast.error).toHaveBeenCalledWith(T.fehler.zweiterFaktor, {
      title: T.installFehler,
    });
  });

  it('shows offline, refreshError, lastUpgrade, missing security info and empty states', async () => {
    const offline = await setup({
      state: testServerUpdates({
        connected: false,
        updates: [],
        totalCount: 0,
        securityCount: 0,
        securityInfoAvailable: false,
        lastUpgrade: create(UpgradeSummarySchema, {
          status: UpgradeStatus.SUCCEEDED,
          upgradedCount: 1,
          upgraded: ['openssl'],
          failed: [],
          rebooted: false,
          rebootRequired: false,
          requestedBy: 'ada',
          error: '',
        }),
      }),
    });
    expect(offline.el.textContent).toContain(T.offlineHinweis);
    expect(offline.el.textContent).toContain(T.keineSicherheitsInfo);
    expect(offline.el.textContent).toContain(T.panelLetzteInstallation);
    expect(offline.el.textContent).toContain(T.leerTitel);
    offline.fixture.destroy();
    TestBed.resetTestingModule();

    const refreshFailed = await setup({
      state: testServerUpdates({ refreshError: 'apt lock held' }),
    });
    expect(refreshFailed.el.textContent).toContain(T.aktualisierungFehlerTitel);
    expect(refreshFailed.el.textContent).toContain('apt lock held');
  });

  it('resets empty filter results, validates search length and reloads on serverId change', async () => {
    const { fixture, el, calls } = await setup({ searchMaxLength: 5 });
    const search = el.querySelector<HTMLInputElement>('#updates-search')!;
    search.value = 'toolong';
    search.dispatchEvent(new Event('input'));
    search.dispatchEvent(new Event('blur'));
    await new Promise((r) => setTimeout(r, 250));
    await settle(fixture);
    expect(el.textContent).toContain(T.sucheZuLang(5));

    // When search exceeds maxLength, filtering ignores it and keeps all 3 rows.
    expect(rowNames(el)).toHaveLength(3);

    search.value = 'zzzz';
    search.dispatchEvent(new Event('input'));
    await new Promise((r) => setTimeout(r, 250));
    await settle(fixture);
    expect(el.textContent).toContain(T.keinTrefferTitel);
    button(el, T.filterZuruecksetzen)!.click();
    await settle(fixture);
    expect(rowNames(el)).toHaveLength(3);

    const box = el.querySelector<HTMLInputElement>('input[aria-label="openssl auswählen"]')!;
    box.click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="updates-selected"]')?.textContent).toContain('1 Paket');

    (
      fixture.componentInstance as unknown as { jobFinished(state: JobState): void }
    ).jobFinished(JobState.FAILED);
    await settle(fixture);
    expect(el.querySelector('[data-testid="updates-selected"]')).not.toBeNull();

    (
      fixture.componentInstance as unknown as { jobFinished(state: JobState): void }
    ).jobFinished(JobState.SUCCEEDED);
    await settle(fixture);
    expect(el.querySelector('[data-testid="updates-selected"]')).toBeNull();

    fixture.componentRef.setInput('serverId', 'srv-2');
    await settle(fixture);
    expect(calls).toContainEqual({ list: ['srv-2'] });
    expect(calls).toContainEqual({ jobs: 'srv-2', size: DEFAULT_UPDATES_SETTINGS.jobs.recentJobs });
  });
});
