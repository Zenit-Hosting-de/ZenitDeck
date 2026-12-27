import { TestBed } from '@angular/core/testing';
import { By } from '@angular/platform-browser';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { ServerSchema, ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { UpdateService } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { ServerNav } from '../../shared/server-nav/server-nav';
import { settle } from '../clusters/spec-helpers';
import { TEXTE } from '../../i18n/texte';
import { testServerUpdates } from './testing';
import { UpdatesPage } from './updates-page';
import { DEFAULT_UPDATES_SETTINGS, UPDATES_SETTINGS } from './updates-settings';
import { UpdatesTab } from './updates-tab';

async function setup(role: Role, opts: { failServer?: boolean } = {}) {
  const serverRequests: string[] = [];
  const transport = createRouterTransport((router) => {
    router.service(ServerService, {
      getServer: (req) => {
        serverRequests.push(req.id);
        if (opts.failServer) {
          throw new ConnectError('missing', Code.NotFound);
        }
        return {
          server: create(ServerSchema, {
            id: req.id,
            name: req.id === 'srv-2' ? 'db-02' : 'web-01',
          }),
        };
      },
      listServers: () => ({ servers: [] }),
    });
    router.service(UpdateService, {
      listUpdates: (req) => ({
        servers: [testServerUpdates({ serverId: req.serverIds[0] ?? 'srv-1' })],
      }),
      listJobs: () => ({ jobs: [] }),
    });
  });
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: {} },
      { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn() } },
      {
        provide: UPDATES_SETTINGS,
        useValue: {
          ...DEFAULT_UPDATES_SETTINGS,
          tabRefreshMs: 0,
          jobs: { ...DEFAULT_UPDATES_SETTINGS.jobs, activeJobPollMs: 0 },
        },
      },
    ],
  });
  TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role }));
  const fixture = TestBed.createComponent(UpdatesPage);
  fixture.componentRef.setInput('id', 'srv-1');
  await settle(fixture);
  return { fixture, el: fixture.nativeElement as HTMLElement, serverRequests };
}

describe('UpdatesPage', () => {
  it.each([
    { role: Role.ADMIN, canWrite: true, isAdmin: true },
    { role: Role.OPERATOR, canWrite: true, isAdmin: false },
    { role: Role.READONLY, canWrite: false, isAdmin: false },
  ])('forwards RBAC flags for role $role to UpdatesTab', async ({ role, canWrite, isAdmin }) => {
    const { fixture } = await setup(role);
    const tab = fixture.debugElement.query(By.directive(UpdatesTab)).componentInstance as UpdatesTab;
    expect(tab.serverId()).toBe('srv-1');
    expect(tab.canWrite()).toBe(canWrite);
    expect(tab.isAdmin()).toBe(isAdmin);
  });

  it('shows the server name in the subtitle and updates when the route id changes', async () => {
    const { fixture, el, serverRequests } = await setup(Role.ADMIN);
    expect(el.textContent).toContain(TEXTE.updates.seitenUntertitel('web-01'));
    const nav = fixture.debugElement.query(By.directive(ServerNav)).componentInstance as ServerNav;
    expect(nav.serverId()).toBe('srv-1');

    fixture.componentRef.setInput('id', 'srv-2');
    await settle(fixture);
    // Both UpdatesPage and its child UpdatesTab independently call getServer for the same id.
    expect(serverRequests).toEqual(['srv-1', 'srv-1', 'srv-2', 'srv-2']);
    expect(el.textContent).toContain(TEXTE.updates.seitenUntertitel('db-02'));
    expect(nav.serverId()).toBe('srv-2');
    const tab = fixture.debugElement.query(By.directive(UpdatesTab)).componentInstance as UpdatesTab;
    expect(tab.serverId()).toBe('srv-2');
  });

  it('falls back to the route id in the subtitle when loading the server fails', async () => {
    const { el } = await setup(Role.READONLY, { failServer: true });
    expect(el.textContent).toContain(TEXTE.updates.seitenUntertitel('srv-1'));
  });
});
