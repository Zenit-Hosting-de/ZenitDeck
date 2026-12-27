import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { LogicalClusterService } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { MetricsService } from '../../../gen/zenitdeck/api/v1/metrics_pb';
import {
  ServerService,
  ServerStatus,
  type Server,
} from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { APP_SETTINGS, DEFAULT_APP_SETTINGS } from '../../core/settings/app-settings';
import { TEXTE } from '../../i18n/texte';
import { testServer, testUser } from '../../testing/fixtures';
import { EnrollDialog } from './enroll-dialog';
import { ServerList } from './server-list';

interface Setup {
  role?: Role;
  servers?: Server[];
  listError?: ConnectError;
  serverListRefreshMs?: number;
}

async function setup(options: Setup = {}) {
  const listCalls: Record<string, string>[] = [];
  const dialog = {
    open: vi.fn(() => ({ closed: of(true) })),
    confirm: vi.fn(() => of(true)),
  };
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn() };
  const servers = options.servers ?? [
    testServer({
      id: 'srv-1',
      name: 'web-01',
      status: ServerStatus.ONLINE,
      labels: { env: 'prod', role: 'web' },
    }),
    testServer({
      id: 'srv-2',
      name: 'db-01',
      status: ServerStatus.OFFLINE,
      labels: { env: 'staging' },
    }),
  ];
  const transport = createRouterTransport((router) => {
    router.service(ServerService, {
      listServers: (req) => {
        listCalls.push({ ...req.labels });
        if (options.listError) {
          throw options.listError;
        }
        const filtered = servers.filter((s) =>
          Object.entries(req.labels).every(([k, v]) => s.labels[k] === v),
        );
        return { servers: filtered };
      },
      listEnrollTokens: () => ({ tokens: [] }),
    });
    router.service(LogicalClusterService, {
      listClusters: () => ({ clusters: [] }),
    });
    router.service(MetricsService, {
      getLatest: () => ({ latest: {} }),
      async *watchLatest(_req, ctx) {
        await new Promise((resolve) => ctx.signal.addEventListener('abort', resolve));
        yield* [];
      },
    });
  });

  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      {
        provide: APP_SETTINGS,
        useValue: {
          ...DEFAULT_APP_SETTINGS,
          serverListRefreshMs: options.serverListRefreshMs ?? 60_000,
          enrollTokensRefreshMs: 60_000,
        },
      },
    ],
  });
  TestBed.inject(SessionStore).set(testUser(options.role ?? Role.ADMIN));
  const fixture = TestBed.createComponent(ServerList);
  await settle(fixture);
  return {
    fixture,
    el: fixture.nativeElement as HTMLElement,
    listCalls,
    dialog,
    toast,
  };
}

async function settle(fixture: ComponentFixture<unknown>, rounds = 5): Promise<void> {
  for (let i = 0; i < rounds; i++) {
    await new Promise((r) => setTimeout(r, 0));
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

const button = (el: HTMLElement, text: string) =>
  [...el.querySelectorAll<HTMLButtonElement>('button')].find((b) =>
    b.textContent?.includes(text),
  );

describe('ServerList', () => {
  let visibilityState: DocumentVisibilityState;
  let visibilityDescriptor: PropertyDescriptor | undefined;

  function setVisibility(state: DocumentVisibilityState): void {
    visibilityState = state;
    document.dispatchEvent(new Event('visibilitychange'));
  }

  beforeEach(() => {
    visibilityState = 'visible';
    visibilityDescriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState');
  });

  afterEach(() => {
    vi.useRealTimers();
    if (visibilityDescriptor) {
      Object.defineProperty(document, 'visibilityState', visibilityDescriptor);
    } else {
      delete (document as { visibilityState?: DocumentVisibilityState }).visibilityState;
    }
    TestBed.resetTestingModule();
  });

  it('lists servers with online count, links, status badges, and labels', async () => {
    const { fixture, el } = await setup();
    expect(el.querySelector('h1')?.textContent).toContain(TEXTE.server.titel);
    expect(el.textContent).toContain(TEXTE.server.untertitel(2, 1));
    const links = [...el.querySelectorAll<HTMLAnchorElement>('tbody a')].map((a) => ({
      text: a.textContent?.trim(),
      href: a.getAttribute('href'),
    }));
    expect(links).toEqual([
      { text: 'db-01', href: '/servers/srv-2' },
      { text: 'web-01', href: '/servers/srv-1' },
    ]);
    expect(el.textContent).toContain('env=prod');
    expect(el.textContent).toContain(TEXTE.status.online);
    expect(el.textContent).toContain(TEXTE.status.offline);
    fixture.destroy();
  });

  it.each([
    { name: 'readonly', role: Role.READONLY, canWrite: false },
    { name: 'operator', role: Role.OPERATOR, canWrite: true },
    { name: 'admin', role: Role.ADMIN, canWrite: true },
  ])('shows add button and enroll tokens for $name: $canWrite', async ({ role, canWrite }) => {
    const { fixture, el } = await setup({ role });
    expect(!!button(el, TEXTE.server.hinzufuegen)).toBe(canWrite);
    expect(!!el.querySelector('app-enroll-tokens')).toBe(canWrite);
    fixture.destroy();
  });

  it('opens the enroll dialog and refreshes afterwards', async () => {
    const { fixture, el, dialog, listCalls } = await setup();
    const callsBefore = listCalls.length;
    button(el, TEXTE.server.hinzufuegen)!.click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(EnrollDialog);
    expect(listCalls.length).toBeGreaterThan(callsBefore);
    fixture.destroy();
  });

  it('shows a load error alert when listing fails', async () => {
    const { fixture, el } = await setup({
      listError: new ConnectError('panel down', Code.Unavailable),
    });
    expect(el.querySelector('z-alert')?.textContent).toContain(TEXTE.server.ladeFehlerTitel);
    expect(el.textContent).toContain(TEXTE.server.erneutLaden);
    fixture.destroy();
  });

  it('shows the empty state when no servers exist', async () => {
    const { fixture, el } = await setup({ servers: [] });
    expect(el.textContent).toContain(TEXTE.server.leerTitel);
    fixture.destroy();
  });

  it('filters by label selector and resets to show all servers', async () => {
    const { fixture, el, listCalls } = await setup();
    const input = el.querySelector<HTMLInputElement>('#server-filter')!;
    input.value = 'env=prod';
    input.dispatchEvent(new Event('input'));
    await new Promise((r) => setTimeout(r, 350));
    await settle(fixture);
    expect(listCalls).toContainEqual({ env: 'prod' });
    const links = [...el.querySelectorAll('tbody a')].map((a) => a.textContent?.trim());
    expect(links).toEqual(['web-01']);

    input.value = 'env=missing';
    input.dispatchEvent(new Event('input'));
    await new Promise((r) => setTimeout(r, 350));
    await settle(fixture);
    expect(el.textContent).toContain(TEXTE.server.keinTrefferTitel);
    button(el, TEXTE.server.filterZuruecksetzen)!.click();
    await settle(fixture);
    expect(el.querySelectorAll('tbody tr')).toHaveLength(2);
    fixture.destroy();
  });

  it('pauses polling while hidden and refreshes immediately when visible again', async () => {
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => visibilityState,
    });
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    const { fixture, listCalls } = await setup({ serverListRefreshMs: 1000 });
    const initialCalls = listCalls.length;
    expect(initialCalls).toBeGreaterThanOrEqual(1);

    vi.advanceTimersByTime(1000);
    await settle(fixture);
    expect(listCalls.length).toBe(initialCalls + 1);

    setVisibility('hidden');
    vi.advanceTimersByTime(5000);
    await settle(fixture);
    expect(listCalls.length).toBe(initialCalls + 1);

    setVisibility('visible');
    await settle(fixture);
    expect(listCalls.length).toBe(initialCalls + 2);

    vi.advanceTimersByTime(1000);
    await settle(fixture);
    expect(listCalls.length).toBe(initialCalls + 3);

    fixture.destroy();
    setVisibility('hidden');
    setVisibility('visible');
    vi.advanceTimersByTime(2000);
    await new Promise((r) => setTimeout(r, 0));
    expect(listCalls.length).toBe(initialCalls + 3);
  });
});
