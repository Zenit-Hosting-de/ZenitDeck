import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { CapabilitiesSchema } from '../../../gen/zenitdeck/agent/v1/agent_pb';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { ServerSchema, ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { ServiceUnitService } from '../../../gen/zenitdeck/api/v1/services_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { TEXTE } from '../../i18n/texte';
import { ServicesPage } from './services-page';
import { DEFAULT_SERVICES_SETTINGS, SERVICES_SETTINGS } from './services-settings';
import { testEntry, testUnit } from './testing';

const T = TEXTE.dienste;

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 4; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

interface SetupOptions {
  id?: string;
  role?: Role;
  capabilities?: Record<string, boolean | undefined>;
  serverError?: ConnectError;
}

async function setup(options: SetupOptions = {}) {
  const serverCalls: string[] = [];
  const listCalls: string[] = [];
  const journalCalls: string[] = [];
  const names: Record<string, string> = {
    'srv-1': 'web-01',
    'srv-2': 'db-01',
  };
  const capabilities = options.capabilities ?? { 'srv-1': true, 'srv-2': false };

  const transport = createRouterTransport((router) => {
    router.service(ServerService, {
      getServer: (req) => {
        serverCalls.push(req.id);
        if (options.serverError) {
          throw options.serverError;
        }
        const services = capabilities[req.id];
        return {
          server: create(ServerSchema, {
            id: req.id,
            name: names[req.id] ?? req.id,
            capabilities:
              services === undefined ? undefined : create(CapabilitiesSchema, { services }),
          }),
        };
      },
    });
    router.service(ServiceUnitService, {
      listUnits: (req) => {
        listCalls.push(req.serverId);
        return { units: [testUnit({ name: `app-${req.serverId}.service` })] };
      },
      queryJournal: (req) => {
        journalCalls.push(req.serverId);
        return { entries: [testEntry(1)], nextCursor: 'c1', truncated: false };
      },
      async *followJournal() {
        yield { entries: [], dropped: 0n };
      },
    });
  });

  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: SERVICES_SETTINGS, useValue: { ...DEFAULT_SERVICES_SETTINGS, unitListRefreshMs: 0 } },
    ],
  });
  if (options.role !== undefined) {
    TestBed.inject(SessionStore).set(
      create(UserSchema, { id: 'u1', username: 'alice', role: options.role }),
    );
  } else {
    TestBed.inject(SessionStore).clear();
  }

  const fixture = TestBed.createComponent(ServicesPage);
  fixture.componentRef.setInput('id', options.id ?? 'srv-1');
  await settle(fixture);
  return {
    fixture,
    el: fixture.nativeElement as HTMLElement,
    serverCalls,
    listCalls,
    journalCalls,
  };
}

describe('ServicesPage', () => {
  it('renders header, nav, services tab, and system journal when services capability is enabled', async () => {
    const { el, serverCalls, listCalls, journalCalls } = await setup({
      id: 'srv-1',
      role: Role.OPERATOR,
      capabilities: { 'srv-1': true },
    });
    expect(serverCalls).toEqual(['srv-1', 'srv-1']);
    expect(listCalls).toEqual(['srv-1']);
    expect(journalCalls).toEqual(['srv-1']);
    expect(el.textContent).toContain(T.seitenTitel);
    expect(el.textContent).toContain(T.seitenUntertitel('web-01'));
    expect(el.querySelector('app-journal-view')).not.toBeNull();
    expect(el.querySelector('a[aria-current="page"]')?.getAttribute('href')).toBe(
      '/servers/srv-1/dienste',
    );
  });

  it('hides the system journal when agent capability services is disabled', async () => {
    const { el, listCalls, journalCalls } = await setup({
      id: 'srv-2',
      role: Role.ADMIN,
      capabilities: { 'srv-2': false },
    });
    expect(listCalls).toEqual([]);
    expect(journalCalls).toEqual([]);
    expect(el.querySelector('app-journal-view')).toBeNull();
    expect(el.querySelector('[data-testid="services-policy"]')).not.toBeNull();
  });

  it('shows the journal and falls back to id in subtitle when capabilities are unknown or getServer fails', async () => {
    const unknown = await setup({
      id: 'srv-x',
      role: Role.ADMIN,
      capabilities: { 'srv-x': undefined },
    });
    expect(unknown.el.querySelector('app-journal-view')).not.toBeNull();
    expect(unknown.journalCalls).toEqual(['srv-x']);

    TestBed.resetTestingModule();
    const failed = await setup({
      id: 'srv-err',
      role: Role.ADMIN,
      serverError: new ConnectError('down', Code.Unavailable),
    });
    expect(failed.el.textContent).toContain(T.seitenUntertitel('srv-err'));
    expect(failed.el.querySelector('app-journal-view')).not.toBeNull();
  });

  it.each([
    { role: undefined, hasActions: false, hasTerminalTab: false },
    { role: Role.READONLY, hasActions: false, hasTerminalTab: false },
    { role: Role.OPERATOR, hasActions: true, hasTerminalTab: true },
    { role: Role.ADMIN, hasActions: true, hasTerminalTab: true },
  ])('propagates role $role to navigation and services tab', async ({ role, hasActions, hasTerminalTab }) => {
    const { el } = await setup({ id: 'srv-1', role, capabilities: { 'srv-1': true } });
    expect(!!el.querySelector(`[aria-label="${T.aktionenFuer('app-srv-1.service')}"]`)).toBe(
      hasActions,
    );
    const tabs = [...el.querySelectorAll('nav a')].map((a) => a.textContent?.trim());
    expect(tabs.includes(TEXTE.serverNavigation.terminal)).toBe(hasTerminalTab);
  });

  it('updates subtitle, hides journal, and reloads when route id changes', async () => {
    const { fixture, el, serverCalls, listCalls, journalCalls } = await setup({
      id: 'srv-1',
      role: Role.ADMIN,
      capabilities: { 'srv-1': true, 'srv-2': false },
    });
    expect(el.querySelector('app-journal-view')).not.toBeNull();

    fixture.componentRef.setInput('id', 'srv-2');
    await settle(fixture);

    expect(serverCalls).toEqual(['srv-1', 'srv-1', 'srv-2', 'srv-2']);
    expect(listCalls).toEqual(['srv-1']);
    expect(journalCalls).toEqual(['srv-1']);
    expect(el.textContent).toContain(T.seitenUntertitel('db-01'));
    expect(el.querySelector('app-journal-view')).toBeNull();
    expect(el.querySelector('[data-testid="services-policy"]')).not.toBeNull();
    expect(el.querySelector('a[aria-current="page"]')?.getAttribute('href')).toBe(
      '/servers/srv-2/dienste',
    );
  });
});
