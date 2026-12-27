import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError } from '@connectrpc/connect';
import { Subject, of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import type { GameserverInstance } from '../../../gen/zenitdeck/api/v1/gameservers_pb';
import { SessionStore } from '../../core/auth/session-store';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { testUser } from '../../testing/fixtures';
import { DeleteGameserverDialog, type DeleteGameserverChoice } from './delete-dialog';
import { GameserverDetail } from './gameserver-detail';
import { GAMESERVER_SOCKET_FACTORY } from './gameserver-console';
import { GameserversApi } from './gameservers-api';
import { DEFAULT_GAMESERVERS_SETTINGS, GAMESERVERS_SETTINGS } from './gameservers-settings';
import { testInstance, testTemplate } from './testing';

function deferred<T>() {
  let resolve!: (v: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 4; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

interface SetupOpts {
  detailRefreshMs?: number;
  waitForInitial?: boolean;
  getInstance?: (id: string, signal?: AbortSignal) => Promise<GameserverInstance | undefined>;
  remove?: (id: string, confirmName: string, removeData: boolean) => Promise<string>;
  update?: ReturnType<typeof vi.fn>;
  control?: ReturnType<typeof vi.fn>;
  deleteChoice?: DeleteGameserverChoice | undefined;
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
    listTemplates: vi.fn(async () => [testTemplate()]),
    control: opts.control ?? vi.fn(async () => testInstance({ playersOnline: 9 })),
    updateGame: vi.fn(async () => 'job-upd'),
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
      return { closed: of(undefined) };
    }),
  };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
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
  TestBed.inject(SessionStore).set(testUser(Role.ADMIN));
  const fixture = TestBed.createComponent(GameserverDetail);
  fixture.componentRef.setInput('id', 'gs-1');
  if (opts.waitForInitial === false) {
    fixture.detectChanges();
  } else if (opts.detailRefreshMs) {
    await flushTimers(fixture);
  } else {
    await settle(fixture);
  }
  return { fixture, el: fixture.nativeElement as HTMLElement, api, toast, dialog };
}

describe('GameserverDetail', () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it('links back to /gameservers (never singular /gameserver)', async () => {
    const { el, fixture } = await setup();
    const links = [...el.querySelectorAll('a[href]')].map((a) => a.getAttribute('href'));
    expect(links).toContain('/gameservers');
    expect(links).not.toContain('/gameserver');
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
