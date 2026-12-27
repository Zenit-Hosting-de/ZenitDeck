import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { Router, provideRouter } from '@angular/router';
import { Code, ConnectError } from '@connectrpc/connect';
import { ZDialog, ZToast } from 'zenit-ui';
import type { GameserverTemplate } from '../../../gen/zenitdeck/api/v1/gameservers_pb';
import type { Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import { ServerApi } from '../../core/api/server-api';
import { TEXTE } from '../../i18n/texte';
import { testServer } from '../../testing/fixtures';
import { GameserverCreate } from './gameserver-create';
import { GameserversApi } from './gameservers-api';
import { DEFAULT_GAMESERVERS_SETTINGS, GAMESERVERS_SETTINGS } from './gameservers-settings';
import { testInstance, testTemplate } from './testing';

const A = TEXTE.gameserver.anlegen;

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

function setup(
  opts: {
    listTemplates?: () => Promise<GameserverTemplate[]>;
    listServers?: () => Promise<Server[]>;
    create?: ReturnType<typeof vi.fn>;
    waitForInitial?: boolean;
  } = {},
) {
  const api = {
    listTemplates: vi.fn(
      opts.listTemplates ??
        (async () => [
          testTemplate(),
          testTemplate({
            id: 'valheim',
            name: 'Valheim',
            description: 'Viking survival',
            minMemoryMb: 0,
            settings: [],
          }),
        ]),
    ),
    create: vi.fn(
      opts.create ?? (async () => ({ instance: testInstance({ id: 'gs-new' }), jobId: 'job-77' })),
    ),
  };
  const serverApi = {
    listServers: vi.fn(
      opts.listServers ??
        (async () => [
          testServer({ id: 'srv-b', name: 'zeta-01' }),
          testServer({ id: 'srv-a', name: '' }),
        ]),
    ),
  };
  const toast = { success: vi.fn(), error: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: GameserversApi, useValue: api },
      { provide: ServerApi, useValue: serverApi },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: {} },
      { provide: GAMESERVERS_SETTINGS, useValue: DEFAULT_GAMESERVERS_SETTINGS },
    ],
  });
  const router = TestBed.inject(Router);
  const navigate = vi.spyOn(router, 'navigate').mockResolvedValue(true);
  const fixture = TestBed.createComponent(GameserverCreate);
  if (opts.waitForInitial === false) {
    fixture.detectChanges();
  }
  return { fixture, el: fixture.nativeElement as HTMLElement, api, serverApi, toast, navigate };
}

describe('GameserverCreate', () => {
  it('links back and cancel actions to /gameservers (never singular /gameserver)', async () => {
    const { fixture, el } = setup();
    await settle(fixture);

    const links = [...el.querySelectorAll('a[href]')].map((a) => a.getAttribute('href'));
    expect(links.filter((href) => href === '/gameservers').length).toBe(2);
    expect(links).not.toContain('/gameserver');
    fixture.destroy();
  });

  it('shows loading skeleton while templates load and empty state when none exist', async () => {
    const tplDef = deferred<GameserverTemplate[]>();
    const { fixture, el } = setup({
      waitForInitial: false,
      listTemplates: () => tplDef.promise,
    });
    expect(el.querySelector('z-skeleton')).not.toBeNull();

    tplDef.resolve([]);
    await settle(fixture);
    expect(el.textContent).toContain(A.keineVorlagen);
    fixture.destroy();
  });

  it('renders error alerts when templates or servers fail to load', async () => {
    const { fixture, el } = setup({
      listTemplates: async () => {
        throw new ConnectError('templates down', Code.Unavailable);
      },
      listServers: async () => {
        throw new ConnectError('servers down', Code.Unavailable);
      },
    });
    await settle(fixture);
    expect(el.textContent).toContain(A.vorlagenFehler);
    expect(el.textContent).toContain(A.serverFehler);
    fixture.destroy();
  });

  it('walks through the 3-step wizard, validates fields, submits create, and navigates', async () => {
    const { fixture, el, api, toast, navigate } = setup();
    await settle(fixture);

    // Step 1: pick Minecraft tile
    const mcTile = el.querySelector('[data-testid="game-minecraft-java"]') as HTMLButtonElement;
    mcTile.click();
    fixture.detectChanges();
    expect(el.textContent).toContain('Official server');
    expect(el.textContent).toContain(A.speicherHinweis(2048));

    const nextStep1 = [...el.querySelectorAll('button')].find(
      (b) => b.textContent?.trim() === A.weiter,
    ) as HTMLButtonElement;
    expect(nextStep1.disabled).toBe(false);
    nextStep1.click();
    fixture.detectChanges();

    // Step 2: servers are sorted with id fallback when name is empty
    const serverSelect = el.querySelector('#gs-create-server') as HTMLSelectElement;
    expect([...serverSelect.options].map((o) => o.textContent?.trim())).toEqual([
      A.serverWaehlen,
      'srv-a',
      'zeta-01',
    ]);

    const nameInput = el.querySelector('#gs-create-name') as HTMLInputElement;
    const versionInput = el.querySelector('#gs-create-version') as HTMLInputElement;
    nameInput.value = 'Bad_Name';
    nameInput.dispatchEvent(new Event('input'));
    nameInput.dispatchEvent(new Event('blur'));
    versionInput.value = '1.21; rm';
    versionInput.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    expect(el.textContent).toContain(A.nameFalsch);
    expect(el.textContent).toContain(A.versionFalsch);

    serverSelect.value = 'srv-b';
    serverSelect.dispatchEvent(new Event('change'));
    nameInput.value = '  mc-prod  ';
    nameInput.dispatchEvent(new Event('input'));
    versionInput.value = '  1.21.4  ';
    versionInput.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    expect(el.textContent).toContain(A.zusammenfassungZiel('zeta-01', 'mc-prod'));

    const nextStep2 = [...el.querySelectorAll('button')].find(
      (b) => !b.disabled && b.textContent?.trim() === A.weiter,
    ) as HTMLButtonElement;
    nextStep2.click();
    fixture.detectChanges();

    // Step 3: submitting without required EULA reveals validation error and blocks API call
    const createBtn = [...el.querySelectorAll('button')].find(
      (b) => b.textContent?.trim() === A.erstellen,
    ) as HTMLButtonElement;
    createBtn.click();
    await settle(fixture);
    expect(api.create).not.toHaveBeenCalled();
    expect(el.textContent).toContain(TEXTE.gameserver.einstellungen.pflicht);

    // Fill required EULA and custom MOTD, uncheck start after install
    const eula = el.querySelector('#gs-create-eula') as HTMLSelectElement;
    eula.value = 'true';
    eula.dispatchEvent(new Event('change'));
    fixture.detectChanges();
    const motd = el.querySelector('#gs-create-motd') as HTMLInputElement;
    motd.value = 'Survival World';
    motd.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    const startCheckbox = [...el.querySelectorAll('z-checkbox')]
      .find((cb) => cb.textContent?.includes(A.starten))
      ?.querySelector('input[type="checkbox"]') as HTMLInputElement;
    startCheckbox.click();
    fixture.detectChanges();

    createBtn.click();
    await settle(fixture);
    expect(api.create).toHaveBeenCalledWith({
      serverId: 'srv-b',
      name: 'mc-prod',
      templateId: 'minecraft-java',
      gameVersion: '1.21.4',
      settings: { eula: 'true', motd: 'Survival World' },
      start: false,
    });
    expect(toast.success).toHaveBeenCalledWith(A.erstellt('mc-prod'));
    expect(navigate).toHaveBeenCalledWith(['/gameservers', 'gs-new'], {
      queryParams: { auftrag: 'job-77' },
    });
    fixture.destroy();
  });

  it('shows createError alert without navigating when API create fails', async () => {
    const { fixture, el, toast, navigate } = setup({
      create: vi.fn(async () => {
        throw new ConnectError('port 25565 already used', Code.AlreadyExists);
      }),
    });
    await settle(fixture);

    const cmp = fixture.componentInstance as unknown as {
      pick: (t: GameserverTemplate) => void;
      serverId: { set: (v: string) => void };
      name: { set: (v: string) => void };
      values: { set: (v: Record<string, string>) => void };
      step: { set: (v: number) => void };
      create: () => Promise<void>;
    };
    cmp.pick(testTemplate());
    cmp.serverId.set('srv-b');
    cmp.name.set('mc1');
    cmp.values.set({ eula: 'true', motd: 'Hi' });
    cmp.step.set(3);
    fixture.detectChanges();

    await cmp.create();
    fixture.detectChanges();
    expect(el.textContent).toContain(A.fehler);
    expect(el.textContent).toContain('port 25565 already used');
    expect(toast.success).not.toHaveBeenCalled();
    expect(navigate).not.toHaveBeenCalled();
    fixture.destroy();
  });
});
