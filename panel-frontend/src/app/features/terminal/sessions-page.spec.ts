import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError } from '@connectrpc/connect';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { SessionStore } from '../../core/auth/session-store';
import { testUser } from '../../testing/fixtures';
import { TerminalSessionsPage } from './sessions-page';
import { TerminalApi } from './terminal-api';
import { testSession } from './testing';
import { TEXTE } from '../../i18n/texte';

async function render(
  options: { role?: Role; list?: TerminalApi['listSessions']; server?: string } = {},
) {
  const listSessions = vi.fn(
    options.list ??
      ((filter: { pageToken?: string } = {}) =>
        Promise.resolve(
          filter.pageToken
            ? { sessions: [testSession({ id: 'sess-3', serverName: 'db-01' })], nextPageToken: '' }
            : {
                sessions: [
                  testSession(),
                  testSession({
                    id: 'sess-2',
                    endedAt: undefined,
                    endReason: '',
                    exitCode: undefined,
                  }),
                ],
                nextPageToken: 'p2',
              },
        )),
  );
  TestBed.configureTestingModule({
    providers: [provideRouter([]), { provide: TerminalApi, useValue: { listSessions } }],
  });
  TestBed.inject(SessionStore).set(testUser(options.role ?? Role.ADMIN));
  const fixture = TestBed.createComponent(TerminalSessionsPage);
  if (options.server) {
    fixture.componentRef.setInput('server', options.server);
  }
  fixture.detectChanges();
  await fixture.whenStable();
  fixture.detectChanges();
  const el = fixture.nativeElement as HTMLElement;
  return {
    fixture,
    el,
    listSessions,
    rows: () => el.querySelectorAll('[data-testid="session-row"]'),
  };
}

describe('TerminalSessionsPage', () => {
  it('lists sessions with replay links for admins and loads more', async () => {
    const { fixture, el, rows, listSessions } = await render();
    expect(listSessions).toHaveBeenCalledWith(
      { serverId: '', pageSize: 50, pageToken: '' },
      expect.any(AbortSignal),
    );
    expect(rows()).toHaveLength(2);
    expect(rows()[0].textContent).toContain('Shell beendet, Exit-Code 0');
    expect(rows()[1].textContent).toContain(TEXTE.terminal.sitzungen.laeuft);
    const link = rows()[0].querySelector<HTMLAnchorElement>(
      'a[aria-label^="Aufzeichnung von admin"]',
    );
    expect(link?.getAttribute('href')).toBe('/audit/terminal-sessions/sess-1');

    const more = [...el.querySelectorAll('button')].find((b) =>
      b.textContent?.includes(TEXTE.terminal.sitzungen.mehrLaden),
    )!;
    more.click();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(rows()).toHaveLength(3);
    expect(listSessions).toHaveBeenLastCalledWith(
      { serverId: '', pageSize: 50, pageToken: 'p2' },
      expect.any(AbortSignal),
    );
  });

  it('hides replay links for operators and filters by server', async () => {
    const { rows, listSessions } = await render({ role: Role.OPERATOR, server: 'srv-1' });
    expect(listSessions).toHaveBeenCalledWith(
      { serverId: 'srv-1', pageSize: 50, pageToken: '' },
      expect.any(AbortSignal),
    );
    expect(rows()[0].querySelector('a[aria-label^="Aufzeichnung"]')).toBeNull();
  });

  it('shows the empty state and errors', async () => {
    const empty = await render({
      list: () => Promise.resolve({ sessions: [], nextPageToken: '' }),
    });
    expect(empty.el.textContent).toContain(TEXTE.terminal.sitzungen.leerTitel);
    TestBed.resetTestingModule();
    const failed = await render({
      list: () => Promise.reject(new ConnectError('nope', Code.PermissionDenied)),
    });
    expect(failed.el.textContent).toContain(TEXTE.terminal.sitzungen.ladeFehlerTitel);
  });
});
