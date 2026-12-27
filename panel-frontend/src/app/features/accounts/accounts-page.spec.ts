import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { AccountService } from '../../../gen/zenitdeck/api/v1/accounts_pb';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { ServerSchema, ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { TEXTE } from '../../i18n/texte';
import { AccountsPage } from './accounts-page';
import { testUser } from './testing';

const T = TEXTE.accounts;

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 4; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

interface Setup {
  id?: string;
  role?: Role;
  serverError?: ConnectError;
}

async function setup(options: Setup = {}) {
  const serverCalls: string[] = [];
  const userCalls: string[] = [];
  const names: Record<string, string> = {
    'srv-1': 'web-01',
    'srv-2': 'db-01',
  };
  const transport = createRouterTransport((router) => {
    router.service(ServerService, {
      getServer: (req) => {
        serverCalls.push(req.id);
        if (options.serverError) {
          throw options.serverError;
        }
        return {
          server: create(ServerSchema, { id: req.id, name: names[req.id] ?? req.id }),
        };
      },
    });
    router.service(AccountService, {
      listServerUsers: (req) => {
        userCalls.push(req.serverId);
        return { users: [testUser({ name: `user-${req.serverId}` })] };
      },
    });
  });

  TestBed.configureTestingModule({
    providers: [provideRouter([]), { provide: CONNECT_TRANSPORT, useValue: transport }],
  });
  if (options.role !== undefined) {
    TestBed.inject(SessionStore).set(
      create(UserSchema, { id: 'u1', username: 'alice', role: options.role }),
    );
  } else {
    TestBed.inject(SessionStore).clear();
  }

  const fixture = TestBed.createComponent(AccountsPage);
  fixture.componentRef.setInput('id', options.id ?? 'srv-1');
  await settle(fixture);
  return { fixture, el: fixture.nativeElement as HTMLElement, serverCalls, userCalls };
}

describe('AccountsPage', () => {
  it('renders header, server navigation and accounts tab for the route id', async () => {
    const { el, serverCalls, userCalls } = await setup({ id: 'srv-1', role: Role.ADMIN });
    expect(serverCalls).toEqual(['srv-1', 'srv-1']);
    expect(userCalls).toEqual(['srv-1']);
    expect(el.textContent).toContain(T.seitenTitel);
    expect(el.textContent).toContain(T.seitenUntertitel('web-01'));
    expect(el.querySelector('[data-testid="user-name"]')?.textContent?.trim()).toBe('user-srv-1');

    const activeTab = el.querySelector('a[aria-current="page"]');
    expect(activeTab?.textContent?.trim()).toBe(TEXTE.serverNavigation.benutzer);
    expect(activeTab?.getAttribute('href')).toBe('/servers/srv-1/accounts');
  });

  it('falls back to the server id in the subtitle when getServer fails', async () => {
    const { el } = await setup({
      id: 'srv-9',
      role: Role.READONLY,
      serverError: new ConnectError('down', Code.Unavailable),
    });
    expect(el.textContent).toContain(T.seitenUntertitel('srv-9'));
  });

  it.each([
    { role: undefined, canCreate: false, hasTerminalTab: false },
    { role: Role.READONLY, canCreate: false, hasTerminalTab: false },
    { role: Role.OPERATOR, canCreate: false, hasTerminalTab: true },
    { role: Role.ADMIN, canCreate: true, hasTerminalTab: true },
  ])('propagates role $role to navigation and accounts tab', async ({ role, canCreate, hasTerminalTab }) => {
    const { el } = await setup({ role });
    expect(!!el.querySelector('[data-testid="action-create-user"]')).toBe(canCreate);
    const tabs = [...el.querySelectorAll('nav a')].map((a) => a.textContent?.trim());
    expect(tabs.includes(TEXTE.serverNavigation.terminal)).toBe(hasTerminalTab);
  });

  it('reloads server info and accounts tab when route id changes', async () => {
    const { fixture, el, serverCalls, userCalls } = await setup({
      id: 'srv-1',
      role: Role.ADMIN,
    });
    expect(el.textContent).toContain(T.seitenUntertitel('web-01'));

    fixture.componentRef.setInput('id', 'srv-2');
    await settle(fixture);

    expect(serverCalls).toEqual(['srv-1', 'srv-1', 'srv-2', 'srv-2']);
    expect(userCalls).toEqual(['srv-1', 'srv-2']);
    expect(el.textContent).toContain(T.seitenUntertitel('db-01'));
    expect(el.querySelector('[data-testid="user-name"]')?.textContent?.trim()).toBe('user-srv-2');
    expect(el.querySelector('a[aria-current="page"]')?.getAttribute('href')).toBe(
      '/servers/srv-2/accounts',
    );
  });
});
