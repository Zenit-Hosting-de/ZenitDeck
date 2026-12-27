import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  GameserverInstanceState,
  GameserverRunStatus,
  GameserverService,
  type GameserverInstance,
} from '../../../gen/zenitdeck/api/v1/gameservers_pb';
import { JobState, UpdateService } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { TEXTE } from '../../i18n/texte';
import { testUser } from '../../testing/fixtures';
import { GameserversPage } from './gameservers-page';
import { DEFAULT_GAMESERVERS_SETTINGS, GAMESERVERS_SETTINGS } from './gameservers-settings';
import { testInstance } from './testing';

const L = TEXTE.gameserver.liste;

interface SetupOpts {
  role?: Role;
  listRefreshMs?: number;
  instances?: GameserverInstance[];
  listError?: ConnectError;
  checkJobId?: string;
  checkError?: ConnectError;
  listHandler?: (refresh: boolean) => Promise<GameserverInstance[]>;
}

async function setup(opts: SetupOpts = {}) {
  const calls: { method: string; refresh?: boolean }[] = [];
  const toast = { success: vi.fn(), error: vi.fn() };
  let failOnceError = opts.listError;
  const defaultInstances = opts.instances ?? [
    testInstance(),
    testInstance({
      id: 'gs-2',
      name: 'valheim',
      templateName: 'Valheim',
      state: GameserverInstanceState.INSTALL_FAILED,
      status: GameserverRunStatus.UNSPECIFIED,
      serverConnected: false,
      playersKnown: false,
      updateAvailable: true,
    }),
  ];
  const transport = createRouterTransport((router) => {
    router.service(GameserverService, {
      listInstances: async (req) => {
        calls.push({ method: 'list', refresh: req.refresh });
        if (opts.listHandler) {
          return { instances: await opts.listHandler(req.refresh) };
        }
        if (failOnceError) {
          const err = failOnceError;
          failOnceError = undefined;
          throw err;
        }
        return { instances: defaultInstances };
      },
      checkGameUpdates: () => {
        calls.push({ method: 'check' });
        if (opts.checkError) {
          throw opts.checkError;
        }
        return { jobId: opts.checkJobId ?? '' };
      },
    });
    router.service(UpdateService, {
      getJob: () => ({
        job: {
          id: opts.checkJobId ?? 'job-check',
          kind: 'gameserver.check_updates',
          state: JobState.SUCCEEDED,
        },
      }),
      watchJob: async function* () {
        yield { jobId: opts.checkJobId ?? 'job-check', seq: 1n, state: JobState.SUCCEEDED };
      },
    });
  });
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: {} },
      {
        provide: GAMESERVERS_SETTINGS,
        useValue: { ...DEFAULT_GAMESERVERS_SETTINGS, listRefreshMs: opts.listRefreshMs ?? 0 },
      },
    ],
  });
  TestBed.inject(SessionStore).set(testUser(opts.role ?? Role.OPERATOR));
  const fixture = TestBed.createComponent(GameserversPage);
  if (opts.listRefreshMs) {
    await flushTimers(fixture);
  } else {
    await settle(fixture);
  }
  return { fixture, el: fixture.nativeElement as HTMLElement, calls, toast };
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 3; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

async function flushTimers(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 4; i++) {
    await vi.advanceTimersByTimeAsync(0);
    fixture.detectChanges();
  }
}

function setVisibility(state: DocumentVisibilityState): void {
  Object.defineProperty(document, 'visibilityState', { value: state, configurable: true });
  document.dispatchEvent(new Event('visibilitychange'));
}

describe('GameserversPage', () => {
  afterEach(() => {
    vi.useRealTimers();
    setVisibility('visible');
  });

  it('lists instances with status, players, ports, and update badge sorted by name/server', async () => {
    const { el, calls, fixture } = await setup({
      role: Role.OPERATOR,
      instances: [
        testInstance({ id: 'gs-b', name: 'mc1', serverName: 'zeta' }),
        testInstance({
          id: 'gs-a',
          name: 'mc1',
          serverName: '',
          serverId: 'alpha-id',
          templateName: '',
          templateId: 'tpl-id',
          installedBuild: '',
          gameVersion: '1.20.6',
          updateAvailable: true,
        }),
        testInstance({
          id: 'gs-v',
          name: 'valheim',
          templateName: 'Valheim',
          state: GameserverInstanceState.INSTALL_FAILED,
          status: GameserverRunStatus.UNSPECIFIED,
          serverConnected: false,
          playersKnown: false,
        }),
      ],
    });
    const rows = [...el.querySelectorAll('tbody tr')].map((r) => r.getAttribute('data-testid'));
    expect(rows).toEqual(['gameserver-row-mc1', 'gameserver-row-mc1', 'gameserver-row-valheim']);
    expect(el.textContent).toContain('alpha-id');
    expect(el.textContent).toContain('tpl-id');
    expect(el.textContent).toContain('1.20.6');
    expect(el.textContent).toContain(L.updateVerfuegbar);

    const vh = el.querySelector('[data-testid="gameserver-row-valheim"]')!;
    expect(vh.textContent).toContain('Installation fehlgeschlagen');
    expect(vh.textContent).toContain(L.getrennt);
    expect(calls[0]).toEqual({ method: 'list', refresh: false });
    expect(el.textContent).toContain(L.anlegen);
    expect(el.textContent).toContain(L.updatesPruefen);
    fixture.destroy();
  });

  it('shows write actions for ADMIN and hides them for READONLY (including empty state)', async () => {
    const admin = await setup({ role: Role.ADMIN, instances: [] });
    expect(admin.el.textContent).toContain(L.leerTitel);
    expect(admin.el.textContent).toContain(L.anlegen);
    expect(admin.el.textContent).toContain(L.updatesPruefen);
    admin.fixture.destroy();

    TestBed.resetTestingModule();
    const ro = await setup({ role: Role.READONLY, instances: [] });
    expect(ro.el.textContent).toContain(L.leerTitel);
    expect(ro.el.textContent).not.toContain(L.anlegen);
    expect(ro.el.textContent).not.toContain(L.updatesPruefen);
    ro.fixture.destroy();
  });

  it('renders error alert with retry and recovers on reload', async () => {
    const { el, calls, fixture } = await setup({
      listError: new ConnectError('backend offline', Code.Unavailable),
    });
    expect(el.textContent).toContain(L.ladeFehler);
    const retryBtn = [...el.querySelectorAll('button')].find(
      (b) => b.textContent?.trim() === L.erneutLaden,
    ) as HTMLButtonElement;
    retryBtn.click();
    await settle(fixture);
    expect(calls.length).toBe(2);
    expect(calls[1]).toEqual({ method: 'list', refresh: true });
    expect(el.textContent).not.toContain(L.ladeFehler);
    expect(el.querySelector('[data-testid="gameserver-row-mc1"]')).not.toBeNull();
    fixture.destroy();
  });

  it('starts checkUpdates job and shows error toast when checkUpdates fails', async () => {
    const ok = await setup({ checkJobId: 'job-check-1' });
    await ok.fixture.componentInstance.checkUpdates();
    await settle(ok.fixture);
    expect(ok.calls.some((c) => c.method === 'check')).toBe(true);
    expect(ok.el.querySelector('[data-testid="job-progress"]')).not.toBeNull();
    ok.fixture.destroy();

    TestBed.resetTestingModule();
    const fail = await setup({
      checkError: new ConnectError('rate limited', Code.ResourceExhausted),
    });
    await fail.fixture.componentInstance.checkUpdates();
    expect(fail.toast.error).toHaveBeenCalledWith(expect.stringContaining('rate limited'), {
      title: L.updatesPruefenFehler,
    });
    fail.fixture.destroy();
  });

  it('pauses visibility polling when hidden, refreshes on visible, and cleans up on destroy', async () => {
    vi.useFakeTimers();
    const { calls, fixture } = await setup({ listRefreshMs: 5000 });
    expect(calls.length).toBe(1);
    expect(calls[0]).toEqual({ method: 'list', refresh: false });

    await vi.advanceTimersByTimeAsync(5000);
    await flushTimers(fixture);
    expect(calls.length).toBe(2);
    expect(calls[1]).toEqual({ method: 'list', refresh: true });

    setVisibility('hidden');
    await vi.advanceTimersByTimeAsync(15000);
    await flushTimers(fixture);
    expect(calls.length).toBe(2);

    setVisibility('visible');
    await flushTimers(fixture);
    expect(calls.length).toBe(3);

    fixture.destroy();
    await vi.advanceTimersByTimeAsync(15000);
    expect(calls.length).toBe(3);
  });
});
