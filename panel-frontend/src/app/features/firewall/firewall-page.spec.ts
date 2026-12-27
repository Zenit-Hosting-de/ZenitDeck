import { signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { FirewallService } from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { Session } from '../../core/auth/session';
import { FirewallPage } from './firewall-page';
import { DEFAULT_FIREWALL_SETTINGS, FIREWALL_SETTINGS } from './firewall-settings';
import { settle } from './spec-helpers';
import { testState } from './testing';
import { TEXTE } from '../../i18n/texte';

async function setup(options: {
  id?: string;
  role?: Role | undefined;
  serverError?: ConnectError;
  names?: Record<string, string>;
} = {}) {
  const names = options.names ?? { 'srv-1': 'edge-01', 'srv-2': 'app-02' };
  const user = signal(options.role === undefined ? undefined : { role: options.role });
  const transport = createRouterTransport((router) => {
    router.service(ServerService, {
      getServer: (req) => {
        if (options.serverError) {
          throw options.serverError;
        }
        return { server: { id: req.id, name: names[req.id] ?? req.id } };
      },
    });
    router.service(FirewallService, {
      getFirewall: (req) => testState({ serverId: req.serverId }),
      listApplies: () => ({ applies: [] }),
      listTemplates: () => ({ templates: [] }),
    });
  });
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      {
        provide: Session,
        useValue: {
          user,
          canOperate: () => (user()?.role ?? Role.UNSPECIFIED) >= Role.OPERATOR,
        },
      },
      {
        provide: FIREWALL_SETTINGS,
        useValue: { ...DEFAULT_FIREWALL_SETTINGS, statusPollMs: 60_000 },
      },
    ],
  });
  const fixture = TestBed.createComponent(FirewallPage);
  fixture.componentRef.setInput('id', options.id ?? 'srv-1');
  await settle(fixture, 6);
  return { fixture, el: fixture.nativeElement as HTMLElement, user };
}

describe('FirewallPage', () => {
  it('displays server name in subtitle and grants write access for ADMIN and OPERATOR', async () => {
    const admin = await setup({ role: Role.ADMIN });
    expect(admin.el.textContent).toContain(TEXTE.firewall.titel);
    expect(admin.el.textContent).toContain(TEXTE.firewall.seitenUntertitel('edge-01'));
    expect(admin.el.querySelector('[data-testid="readonly-hint"]')).toBeNull();
    expect(admin.el.querySelector('[data-testid="plan-create"]')).not.toBeNull();
    expect(admin.el.querySelector('a[href="/servers/srv-1/firewall"]')).not.toBeNull();
    expect(admin.el.querySelector('a[href="/servers/srv-1/terminal"]')).not.toBeNull();

    TestBed.resetTestingModule();
    const op = await setup({ role: Role.OPERATOR });
    expect(op.el.querySelector('[data-testid="plan-create"]')).not.toBeNull();
  });

  it('treats READONLY and missing session user as read-only', async () => {
    const readonly = await setup({ role: Role.READONLY });
    expect(readonly.el.querySelector('[data-testid="readonly-hint"]')).not.toBeNull();
    expect(readonly.el.querySelector('[data-testid="plan-create"]')).toBeNull();
    expect(readonly.el.querySelector('a[href="/servers/srv-1/terminal"]')).toBeNull();

    TestBed.resetTestingModule();
    const anon = await setup({ role: undefined });
    expect(anon.el.querySelector('[data-testid="readonly-hint"]')).not.toBeNull();
    expect(anon.el.querySelector('[data-testid="plan-create"]')).toBeNull();
  });

  it('falls back to server id in subtitle when getServer fails and updates on id change', async () => {
    const failing = await setup({
      id: 'srv-missing',
      role: Role.OPERATOR,
      serverError: new ConnectError('not found', Code.NotFound),
    });
    expect(failing.el.textContent).toContain(TEXTE.firewall.seitenUntertitel('srv-missing'));

    TestBed.resetTestingModule();
    const page = await setup({ id: 'srv-1', role: Role.OPERATOR });
    expect(page.el.textContent).toContain(TEXTE.firewall.seitenUntertitel('edge-01'));
    page.fixture.componentRef.setInput('id', 'srv-2');
    await settle(page.fixture, 6);
    expect(page.el.textContent).toContain(TEXTE.firewall.seitenUntertitel('app-02'));
  });
});
