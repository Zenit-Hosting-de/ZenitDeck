import { signal } from '@angular/core';
import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { By } from '@angular/platform-browser';
import { provideRouter } from '@angular/router';
import { Role, type User } from '../../../gen/zenitdeck/api/v1/auth_pb';
import type { Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import { ServerApi } from '../../core/api/server-api';
import { Session } from '../../core/auth/session';
import { TEXTE } from '../../i18n/texte';
import { testServer, testUser } from '../../testing/fixtures';
import { ContainersApi } from './containers-api';
import { ContainersPage } from './containers-page';
import { CONTAINERS_SETTINGS, DEFAULT_CONTAINERS_SETTINGS } from './containers-settings';
import { ContainersTab } from './containers-tab';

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
  user: User | undefined,
  getServer: (id: string) => Promise<Server> = async (id) => testServer({ id, name: 'prod-web-01' }),
) {
  const userSig = signal(user);
  const serverApi = { getServer: vi.fn(getServer) };
  const containersApi = {
    getRuntime: vi.fn(async () => ({ connected: false, runtime: undefined })),
  };
  const session = {
    user: userSig,
    canOperate: () => (userSig()?.role ?? Role.READONLY) >= Role.OPERATOR,
  };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: ServerApi, useValue: serverApi },
      { provide: ContainersApi, useValue: containersApi },
      { provide: Session, useValue: session },
      {
        provide: CONTAINERS_SETTINGS,
        useValue: { ...DEFAULT_CONTAINERS_SETTINGS, listRefreshMs: 0 },
      },
    ],
  });
  const fixture = TestBed.createComponent(ContainersPage);
  fixture.componentRef.setInput('id', 'srv-42');
  fixture.detectChanges();
  return { fixture, el: fixture.nativeElement as HTMLElement, serverApi };
}

describe('ContainersPage', () => {
  it('shows server id while loading, then switches subtitle to server name', async () => {
    const pending = deferred<Server>();
    const { fixture, el } = setup(testUser(Role.ADMIN), () => pending.promise);

    expect(el.textContent).toContain(TEXTE.container.seitenUntertitel('srv-42'));
    pending.resolve(testServer({ id: 'srv-42', name: 'prod-web-01' }));
    await settle(fixture);
    expect(el.textContent).toContain(TEXTE.container.seitenUntertitel('prod-web-01'));
  });

  it('keeps server id in subtitle when loading the server fails', async () => {
    const { fixture, el } = setup(testUser(Role.READONLY), async () => {
      throw new Error('boom');
    });
    await settle(fixture);
    expect(el.textContent).toContain(TEXTE.container.seitenUntertitel('srv-42'));
  });

  const roleCases: [string, User | undefined, Role, boolean][] = [
    ['ADMIN passes ADMIN and shows terminal nav tab', testUser(Role.ADMIN), Role.ADMIN, true],
    [
      'OPERATOR passes OPERATOR and shows terminal nav tab',
      testUser(Role.OPERATOR),
      Role.OPERATOR,
      true,
    ],
    [
      'READONLY passes READONLY and hides terminal nav tab',
      testUser(Role.READONLY),
      Role.READONLY,
      false,
    ],
    ['missing user defaults to READONLY', undefined, Role.READONLY, false],
  ];
  for (const [name, user, expectedRole, showsTerminalNav] of roleCases) {
    it(name, async () => {
      const { fixture, el } = setup(user);
      await settle(fixture);
      const tab = fixture.debugElement.query(By.directive(ContainersTab))
        .componentInstance as ContainersTab;
      expect(tab.serverId()).toBe('srv-42');
      expect(tab.role()).toBe(expectedRole);
      const navText = el.querySelector('app-server-nav')?.textContent ?? '';
      expect(navText.includes(TEXTE.serverNavigation.terminal)).toBe(showsTerminalNav);
    });
  }
});
