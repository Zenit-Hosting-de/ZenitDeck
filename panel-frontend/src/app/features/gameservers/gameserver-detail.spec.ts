import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { Router, provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { Subject, of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  GameserverInstanceState,
  GameserverRunStatus,
  type GameserverInstance,
  type GameserverTemplate,
} from '../../../gen/zenitdeck/api/v1/gameservers_pb';
import { JobState, UpdateService } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { TEXTE } from '../../i18n/texte';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { testUser } from '../../testing/fixtures';
import { DeleteGameserverDialog, type DeleteGameserverChoice } from './delete-dialog';
import { GameserverDetail } from './gameserver-detail';
import { GAMESERVER_SOCKET_FACTORY } from './gameserver-console';
import { GameserversApi } from './gameservers-api';
import { DEFAULT_GAMESERVERS_SETTINGS, GAMESERVERS_SETTINGS } from './gameservers-settings';
import { testInstance, testTemplate } from './testing';
import { UpdateGameDialog, type UpdateGameChoice } from './update-dialog';

const D = TEXTE.gameserver.detail;
const E = TEXTE.gameserver.einstellungen;

function deferred<T>() {
  let resolve!: (v: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function setVisibility(state: DocumentVisibilityState): void {
  Object.defineProperty(document, 'visibilityState', { value: state, configurable: true });
  document.dispatchEvent(new Event('visibilitychange'));
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 4; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

interface SetupOpts {
  role?: Role;
  detailRefreshMs?: number;
  waitForInitial?: boolean;
  template?: GameserverTemplate;
  getInstance?: (id: string, signal?: AbortSignal) => Promise<GameserverInstance | undefined>;
  remove?: (id: string, confirmName: string, removeData: boolean) => Promise<string>;
  updateGame?: (id: string, version: string, validate: boolean) => Promise<string>;
  update?: ReturnType<typeof vi.fn>;
  control?: ReturnType<typeof vi.fn>;
  deleteChoice?: DeleteGameserverChoice | undefined;
  updateChoice?: UpdateGameChoice | undefined;
  stepUpResult?: boolean | undefined;
}

async function flushTimers(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 4; i++) {
    await vi.advanceTimersByTimeAsync(0);
    fixture.detectChanges();
  }
}

async function setup(opts: SetupOpts = {}) {
  const api = {
    getInstance: vi.fn(
      opts.getInstance ??
        (async (id: string) => testInstance({ id, name: id === 'gs-2' ? 'mc2' : 'mc1' })),
    ),
    listTemplates: vi.fn(async () => [opts.template ?? testTemplate()]),
    control: opts.control ?? vi.fn(async () => testInstance({ playersOnline: 9 })),
    updateGame: vi.fn(opts.updateGame ?? (async () => 'job-upd')),
    remove: vi.fn(opts.remove ?? (async () => 'job-del')),
    update:
      opts.update ??
      vi.fn(async (req: { settings: Record<string, string>; expectedVersion: number }) =>
        testInstance({
          version: req.expectedVersion + 1,
          settings: { ...testInstance().settings, ...req.settings },
        }),
      ),
    consoleTicket: vi.fn(async () => ({ ticket: 't', path: '/ws/gameservers/console' })),
    sendCommand: vi.fn(async () => ''),
  };
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn() };
  const dialog = {
    open: vi.fn((component: unknown) => {
      if (component === StepUpDialog) {
        return { closed: of(opts.stepUpResult) };
      }
      if (component === DeleteGameserverDialog) {
        return { closed: of(opts.deleteChoice) };
      }
      if (component === UpdateGameDialog) {
        return { closed: of(opts.updateChoice) };
      }
      return { closed: of(undefined) };
    }),
  };
  const transport = createRouterTransport((router) =>
    router.service(UpdateService, {
      getJob: (req) => ({
        job: { id: req.jobId, kind: 'gameserver.update', state: JobState.RUNNING },
      }),
      watchJob: async function* (req) {
        yield { jobId: req.jobId, seq: 1n, state: JobState.RUNNING };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: GameserversApi, useValue: api },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
      {
        provide: GAMESERVERS_SETTINGS,
        useValue: { ...DEFAULT_GAMESERVERS_SETTINGS, detailRefreshMs: opts.detailRefreshMs ?? 0 },
      },
      { provide: GAMESERVER_SOCKET_FACTORY, useValue: vi.fn() },
    ],
  });
  TestBed.inject(SessionStore).set(testUser(opts.role ?? Role.ADMIN));
  const router = TestBed.inject(Router);
  const navigate = vi.spyOn(router, 'navigate').mockResolvedValue(true);
  const fixture = TestBed.createComponent(GameserverDetail);
  fixture.componentRef.setInput('id', 'gs-1');
  if (opts.waitForInitial === false) {
    fixture.detectChanges();
  } else if (opts.detailRefreshMs) {
    await flushTimers(fixture);
  } else {
    await settle(fixture);
  }
  return { fixture, el: fixture.nativeElement as HTMLElement, api, toast, dialog, navigate };
}

describe('GameserverDetail', () => {
  afterEach(() => {
    vi.useRealTimers();
    setVisibility('visible');
  });

  it('links back to /gameservers (never singular /gameserver)', async () => {
    const { el, fixture } = await setup();
    const links = [...el.querySelectorAll('a[href]')].map((a) => a.getAttribute('href'));
    expect(links).toContain('/gameservers');
    expect(links).not.toContain('/gameserver');
    fixture.destroy();
  });

  const clickTab = (el: HTMLElement, fixture: ComponentFixture<unknown>, label: string) => {
    const tab = [...el.querySelectorAll('[role="tab"]')].find(
      (b) => b.textContent?.trim() === label,
    ) as HTMLButtonElement;
    tab.click();
    fixture.detectChanges();
  };

  it('shows actions for OPERATOR and hides write controls for READONLY', async () => {
    const op = await setup({ role: Role.OPERATOR });
    expect(op.el.textContent).toContain(D.stoppen);
    expect(op.el.textContent).toContain(D.neustarten);
    expect(op.el.textContent).toContain(D.aktualisieren);
    expect(op.el.textContent).toContain(D.loeschen);
    clickTab(op.el, op.fixture, D.einstellungen);
    expect(op.el.textContent).toContain(E.speichern);
    op.fixture.destroy();

    TestBed.resetTestingModule();
    const ro = await setup({ role: Role.READONLY });
    expect(ro.el.textContent).not.toContain(D.stoppen);
    expect(ro.el.textContent).not.toContain(D.neustarten);
    expect(ro.el.textContent).not.toContain(D.aktualisieren);
    expect(ro.el.textContent).not.toContain(D.loeschen);
    clickTab(ro.el, ro.fixture, D.einstellungen);
    expect(ro.el.textContent).not.toContain(E.speichern);
    clickTab(ro.el, ro.fixture, D.konsole);
    const consoleBtn = ro.el.querySelector(
      '[data-testid="gameserver-console"] button',
    ) as HTMLButtonElement;
    expect(consoleBtn.disabled).toBe(true);
    ro.fixture.destroy();
  });

  it('shows loading skeleton and recovers from getInstance error on retry', async () => {
    const first = deferred<GameserverInstance | undefined>();
    let calls = 0;
    const { fixture, el } = await setup({
      waitForInitial: false,
      getInstance: () => {
        calls++;
        return calls === 1 ? first.promise : Promise.resolve(testInstance({ name: 'recovered' }));
      },
    });
    expect(el.querySelector('z-skeleton')).not.toBeNull();

    first.reject(new ConnectError('offline', Code.Unavailable));
    await settle(fixture);
    expect(el.textContent).toContain(D.ladeFehler);

    const retry = [...el.querySelectorAll('button')].find(
      (b) => b.textContent?.trim() === TEXTE.gameserver.liste.erneutLaden,
    ) as HTMLButtonElement;
    retry.click();
    await settle(fixture);
    expect(el.textContent).toContain('recovered');
    expect(el.textContent).not.toContain(D.ladeFehler);
    fixture.destroy();
  });

  it('shows offline, error, update-available, and non-interactive console banners', async () => {
    const { fixture, el } = await setup({
      template: testTemplate({ console: 'none' }),
      getInstance: async () =>
        testInstance({
          serverConnected: false,
          error: 'disk full',
          updateAvailable: true,
          latestBuild: '1.21.5',
        }),
    });
    expect(el.textContent).toContain(D.offlineTitel);
    expect(el.querySelector('[data-testid="gameserver-error"]')?.textContent).toContain(
      'disk full',
    );
    expect(el.textContent).toContain(D.updateTitel('1.21.5'));
    clickTab(el, fixture, D.konsole);
    expect(el.textContent).toContain(TEXTE.gameserver.konsole.ohneKonsole);
    fixture.destroy();
  });

  it('wraps remove in StepUp and retries after verification', async () => {
    let calls = 0;
    const { fixture, api, dialog, toast } = await setup({
      deleteChoice: { confirmName: 'mc1', removeData: true },
      stepUpResult: true,
      remove: async () => {
        calls++;
        if (calls === 1) {
          throw new ConnectError('fresh second factor required: delete', Code.PermissionDenied);
        }
        return 'job-42';
      },
    });
    const inst = testInstance();
    await fixture.componentInstance.remove(inst);
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(api.remove).toHaveBeenCalledTimes(2);
    expect(toast.error).not.toHaveBeenCalled();
    expect(toast.success).toHaveBeenCalled();
    expect((fixture.componentInstance as unknown as { jobId: () => string }).jobId()).toBe('job-42');
    fixture.destroy();
  });

  it('suppresses red error toast when Step-Up is canceled on remove', async () => {
    const { fixture, api, dialog, toast } = await setup({
      deleteChoice: { confirmName: 'mc1', removeData: false },
      stepUpResult: undefined,
      remove: async () => {
        throw new ConnectError('fresh second factor required: delete', Code.PermissionDenied);
      },
    });
    await fixture.componentInstance.remove(testInstance());
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(api.remove).toHaveBeenCalledTimes(1);
    expect(toast.error).not.toHaveBeenCalled();
    expect(toast.success).not.toHaveBeenCalled();
    fixture.destroy();
  });

  it('handles remove dialog dismissal and surfaces non-StepUp errors', async () => {
    const dismissed = await setup({ deleteChoice: undefined });
    await dismissed.fixture.componentInstance.remove(testInstance());
    expect(dismissed.api.remove).not.toHaveBeenCalled();
    expect(dismissed.toast.error).not.toHaveBeenCalled();
    dismissed.fixture.destroy();

    TestBed.resetTestingModule();
    const failed = await setup({
      deleteChoice: { confirmName: 'mc1', removeData: false },
      remove: async () => {
        throw new ConnectError('busy', Code.FailedPrecondition);
      },
    });
    await failed.fixture.componentInstance.remove(testInstance());
    expect(failed.toast.error).toHaveBeenCalledWith(expect.stringContaining('busy'), {
      title: TEXTE.gameserver.loeschen.fehler,
    });
    failed.fixture.destroy();
  });

  it('handles control verbs success and error toasts', async () => {
    const ok = await setup({
      control: vi.fn(async () => testInstance({ status: GameserverRunStatus.STOPPED })),
    });
    await ok.fixture.componentInstance.control('start');
    await ok.fixture.componentInstance.control('stop');
    await ok.fixture.componentInstance.control('restart');
    expect(ok.toast.success).toHaveBeenCalledWith(D.gestartet('mc1'));
    expect(ok.toast.success).toHaveBeenCalledWith(D.gestoppt('mc1'));
    expect(ok.toast.success).toHaveBeenCalledWith(D.neugestartet('mc1'));
    ok.fixture.destroy();

    TestBed.resetTestingModule();
    const fail = await setup({
      control: vi.fn(async () => {
        throw new ConnectError('agent down', Code.Unavailable);
      }),
    });
    await fail.fixture.componentInstance.control('restart');
    expect(fail.toast.error).toHaveBeenCalledWith(expect.stringContaining('agent down'), {
      title: D.aktionFehler('mc1'),
    });
    fail.fixture.destroy();
  });

  it('handles updateGame dialog with Steam flag, dismiss, success, and error', async () => {
    const ok = await setup({
      template: testTemplate({ steamAppId: 896660 }),
      updateChoice: { gameVersion: '1.21.5', validate: true },
    });
    await ok.fixture.componentInstance.updateGame(testInstance());
    expect(ok.dialog.open).toHaveBeenCalledWith(UpdateGameDialog, {
      data: { name: 'mc1', steam: true },
    });
    expect(ok.api.updateGame).toHaveBeenCalledWith('gs-1', '1.21.5', true);
    expect(ok.toast.success).toHaveBeenCalledWith(TEXTE.gameserver.update.gestartet('mc1'));
    ok.fixture.destroy();

    TestBed.resetTestingModule();
    const fail = await setup({
      updateChoice: { gameVersion: '', validate: false },
      updateGame: async () => {
        throw new ConnectError('update blocked', Code.FailedPrecondition);
      },
    });
    await fail.fixture.componentInstance.updateGame(testInstance());
    expect(fail.toast.error).toHaveBeenCalledWith(expect.stringContaining('update blocked'), {
      title: TEXTE.gameserver.update.fehler,
    });
    fail.fixture.destroy();
  });

  it('shows active jobId of busy instance and navigates on successful delete jobFinished', async () => {
    const { fixture, api, navigate } = await setup({
      deleteChoice: { confirmName: 'mc1', removeData: false },
      getInstance: async () =>
        testInstance({ state: GameserverInstanceState.INSTALLING, jobId: 'job-install' }),
    });
    const cmp = fixture.componentInstance as unknown as {
      jobId: () => string;
      jobFinished: (s: JobState) => void;
    };
    expect(cmp.jobId()).toBe('job-install');

    await fixture.componentInstance.remove(testInstance());
    await settle(fixture);
    cmp.jobFinished(JobState.FAILED);
    await settle(fixture);
    expect(navigate).not.toHaveBeenCalled();
    expect(api.getInstance).toHaveBeenCalledTimes(3);

    await fixture.componentInstance.remove(testInstance());
    await settle(fixture);
    cmp.jobFinished(JobState.SUCCEEDED);
    expect(navigate).toHaveBeenCalledWith(['/gameservers']);
    fixture.destroy();
  });

  it('validates save, reports no-op changes, honors restartAfter=false, and surfaces save errors', async () => {
    const { fixture, api, toast } = await setup({
      update: vi.fn(async () => {
        throw new ConnectError('version conflict', Code.Aborted);
      }),
    });
    const cmp = fixture.componentInstance as unknown as {
      values: () => Record<string, string>;
      setValues: (v: Record<string, string>) => void;
      restartAfter: { set: (v: boolean) => void };
      save: (e: Event) => Promise<void>;
    };

    await cmp.save(new Event('submit'));
    expect(api.update).not.toHaveBeenCalled();
    expect(toast.info).toHaveBeenCalledWith(E.keineAenderung);

    cmp.setValues({ ...cmp.values(), port: '80' });
    await cmp.save(new Event('submit'));
    expect(api.update).not.toHaveBeenCalled();

    cmp.setValues({ ...cmp.values(), port: '25565', motd: 'New MOTD' });
    cmp.restartAfter.set(false);
    await cmp.save(new Event('submit'));
    expect(api.update).toHaveBeenCalledWith({
      id: 'gs-1',
      expectedVersion: 4,
      settings: { motd: 'New MOTD' },
      resetKeys: [],
      restart: false,
    });
    expect(toast.error).toHaveBeenCalledWith(expect.stringContaining('version conflict'), {
      title: E.fehler,
    });
    expect(cmp.values()['motd']).toBe('New MOTD');
    fixture.destroy();
  });

  it('preserves dirty settings and resetKeys across auto-refresh while updating live facts', async () => {
    vi.useFakeTimers();
    let current = testInstance({ version: 4, playersOnline: 3 });
    const { fixture, el, api } = await setup({
      detailRefreshMs: 1000,
      getInstance: async () => current,
    });
    const cmp = fixture.componentInstance as unknown as {
      values: () => Record<string, string>;
      resetKeys: () => ReadonlySet<string>;
      setValues: (v: Record<string, string>) => void;
      toggleReset: (k: string) => void;
      save: (e: Event) => Promise<void>;
    };
    expect(cmp.values()['motd']).toBe('Hi');
    expect(el.textContent).toContain('3 von 20');

    cmp.setValues({ ...cmp.values(), motd: 'Unsaved MOTD', rcon_password: 'new-secret-password' });
    cmp.toggleReset('pvp');
    fixture.detectChanges();

    current = testInstance({
      version: 5,
      playersOnline: 17,
      settings: { ...current.settings, motd: 'Server MOTD', max_players: '50' },
    });
    await vi.advanceTimersByTimeAsync(1000);
    await flushTimers(fixture);

    expect(el.textContent).toContain('17 von 20');
    expect(cmp.values()['motd']).toBe('Unsaved MOTD');
    expect(cmp.values()['rcon_password']).toBe('new-secret-password');
    expect(cmp.resetKeys().has('pvp')).toBe(true);

    // Saving diffs against the edited baseline/version, not the concurrent remote change.
    await cmp.save(new Event('submit'));
    expect(api.update).toHaveBeenCalledWith({
      id: 'gs-1',
      expectedVersion: 4,
      settings: { motd: 'Unsaved MOTD', rcon_password: 'new-secret-password' },
      resetKeys: ['pvp'],
      restart: true,
    });
    expect(cmp.values()['rcon_password']).toBe('');
    expect(cmp.resetKeys().size).toBe(0);

    // Once clean, subsequent auto-refresh reflects server-side changes.
    current = testInstance({
      version: 6,
      playersOnline: 18,
      settings: { ...current.settings, motd: 'Remote After Save' },
    });
    await vi.advanceTimersByTimeAsync(1000);
    await flushTimers(fixture);
    expect(cmp.values()['motd']).toBe('Remote After Save');
    fixture.destroy();
  });

  it('pauses detail polling when hidden, skips while saving, resumes on visible, and stops on destroy', async () => {
    vi.useFakeTimers();
    const saveDef = deferred<GameserverInstance | undefined>();
    const { fixture, api } = await setup({
      detailRefreshMs: 1000,
      update: vi.fn(() => saveDef.promise),
    });
    expect(api.getInstance).toHaveBeenCalledTimes(1);

    setVisibility('hidden');
    await vi.advanceTimersByTimeAsync(5000);
    await flushTimers(fixture);
    expect(api.getInstance).toHaveBeenCalledTimes(1);

    setVisibility('visible');
    await flushTimers(fixture);
    expect(api.getInstance).toHaveBeenCalledTimes(2);

    const cmp = fixture.componentInstance as unknown as {
      values: () => Record<string, string>;
      setValues: (v: Record<string, string>) => void;
      save: (e: Event) => Promise<void>;
    };
    cmp.setValues({ ...cmp.values(), motd: 'Saving...' });
    const saving = cmp.save(new Event('submit'));
    await vi.advanceTimersByTimeAsync(3000);
    await flushTimers(fixture);
    expect(api.getInstance).toHaveBeenCalledTimes(2);

    saveDef.resolve(testInstance({ version: 5 }));
    await saving;

    fixture.destroy();
    await vi.advanceTimersByTimeAsync(5000);
    expect(api.getInstance).toHaveBeenCalledTimes(2);
  });

  it('ignores stale getInstance response after route :id changes', async () => {
    const gs1 = deferred<GameserverInstance | undefined>();
    const gs2 = deferred<GameserverInstance | undefined>();
    const { fixture, el } = await setup({
      waitForInitial: false,
      getInstance: (id) => (id === 'gs-1' ? gs1.promise : gs2.promise),
    });

    fixture.componentRef.setInput('id', 'gs-2');
    fixture.detectChanges();
    gs2.resolve(testInstance({ id: 'gs-2', name: 'second-server' }));
    await settle(fixture);
    expect(el.textContent).toContain('second-server');

    gs1.resolve(testInstance({ id: 'gs-1', name: 'stale-first-server' }));
    await settle(fixture);
    expect(el.textContent).toContain('second-server');
    expect(el.textContent).not.toContain('stale-first-server');
    fixture.destroy();
  });

  it('ignores stale in-flight control, remove dialog, and save after route :id changes', async () => {
    const ctlDeferred = deferred<GameserverInstance | undefined>();
    const saveDeferred = deferred<GameserverInstance | undefined>();
    const deleteClosed = new Subject<DeleteGameserverChoice | undefined>();
    const { fixture, api, toast, dialog } = await setup({
      control: vi.fn(() => ctlDeferred.promise),
      update: vi.fn(() => saveDeferred.promise),
    });
    dialog.open.mockImplementation((component: unknown) =>
      component === DeleteGameserverDialog
        ? { closed: deleteClosed.asObservable() }
        : { closed: of(undefined) },
    );

    const cmp = fixture.componentInstance as unknown as {
      values: () => Record<string, string>;
      setValues: (v: Record<string, string>) => void;
      save: (e: Event) => Promise<void>;
      jobId: () => string;
    };
    const inst1 = testInstance({ id: 'gs-1', name: 'mc1' });
    const ctlDone = fixture.componentInstance.control('start');
    const rmDone = fixture.componentInstance.remove(inst1);
    cmp.setValues({ ...cmp.values(), motd: 'Draft for gs-1' });
    const saveDone = cmp.save(new Event('submit'));

    fixture.componentRef.setInput('id', 'gs-2');
    await settle(fixture);

    deleteClosed.next({ confirmName: 'mc1', removeData: true });
    deleteClosed.complete();
    ctlDeferred.resolve(testInstance({ id: 'gs-1', name: 'mc1', playersOnline: 99 }));
    saveDeferred.resolve(testInstance({ id: 'gs-1', name: 'mc1', version: 9 }));
    await Promise.all([ctlDone, rmDone, saveDone]);
    await settle(fixture);

    expect(api.remove).not.toHaveBeenCalled();
    expect(toast.success).not.toHaveBeenCalled();
    expect(toast.error).not.toHaveBeenCalled();
    expect(cmp.jobId()).toBe('');
    expect((fixture.nativeElement as HTMLElement).textContent).toContain('mc2');
    expect((fixture.nativeElement as HTMLElement).textContent).not.toContain('99 von 20');
    fixture.destroy();
  });
});

