import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { createRouterTransport } from '@connectrpc/connect';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  GameserverInstanceState,
  GameserverRunStatus,
  GameserverService,
} from '../../../gen/zenitdeck/api/v1/gameservers_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { testUser } from '../../testing/fixtures';
import { GameserversPage } from './gameservers-page';
import { GAMESERVERS_SETTINGS, DEFAULT_GAMESERVERS_SETTINGS } from './gameservers-settings';
import { testInstance } from './testing';
import { TEXTE } from '../../i18n/texte';

const L = TEXTE.gameserver.liste;

async function setup(role: Role) {
  const calls: { method: string; refresh?: boolean }[] = [];
  const toast = { success: vi.fn(), error: vi.fn() };
  const transport = createRouterTransport((router) =>
    router.service(GameserverService, {
      listInstances: (req) => {
        calls.push({ method: 'list', refresh: req.refresh });
        return {
          instances: [
            testInstance(),
            testInstance({
              id: 'gs-2',
              name: 'valheim',
              templateName: 'Valheim',
              state: GameserverInstanceState.INSTALL_FAILED,
              status: GameserverRunStatus.UNSPECIFIED,
              serverConnected: false,
              playersKnown: false,
            }),
          ],
        };
      },
      checkGameUpdates: () => {
        calls.push({ method: 'check' });
        return { jobId: '' };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: {} },
      {
        provide: GAMESERVERS_SETTINGS,
        useValue: { ...DEFAULT_GAMESERVERS_SETTINGS, listRefreshMs: 0 },
      },
    ],
  });
  TestBed.inject(SessionStore).set(testUser(role));
  const fixture = TestBed.createComponent(GameserversPage);
  await settle(fixture);
  return { fixture, el: fixture.nativeElement as HTMLElement, calls, toast };
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  await fixture.whenStable();
  fixture.detectChanges();
}

describe('GameserversPage', () => {
  it('lists instances with status, players and ports', async () => {
    const { el, calls } = await setup(Role.OPERATOR);
    const mc = el.querySelector('[data-testid="gameserver-row-mc1"]')!;
    expect(mc.textContent).toContain('Läuft');
    expect(mc.textContent).toContain('3 von 20');
    expect(mc.textContent).toContain('25565/tcp');
    const vh = el.querySelector('[data-testid="gameserver-row-valheim"]')!;
    expect(vh.textContent).toContain('Installation fehlgeschlagen');
    expect(vh.textContent).toContain(L.getrennt);
    expect(calls[0]).toEqual({ method: 'list', refresh: false });
    expect(el.textContent).toContain(L.anlegen);
    expect(el.textContent).toContain(L.updatesPruefen);
  });

  it('hides write actions for read-only users', async () => {
    const { el } = await setup(Role.READONLY);
    expect(el.textContent).not.toContain(L.anlegen);
    expect(el.textContent).not.toContain(L.updatesPruefen);
  });
});
