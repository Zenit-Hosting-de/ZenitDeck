import { TestBed } from '@angular/core/testing';
import { GameserversApi } from './gameservers-api';
import { GAMESERVER_SOCKET_FACTORY, GameserverConsole } from './gameserver-console';
import { GAMESERVERS_SETTINGS, DEFAULT_GAMESERVERS_SETTINGS } from './gameservers-settings';

describe('GameserverConsole', () => {
  function setup() {
    let resolveTicket: (t: { ticket: string; path: string }) => void = () => undefined;
    const api = {
      consoleTicket: vi.fn(
        () =>
          new Promise<{ ticket: string; path: string }>((r) => {
            resolveTicket = r;
          }),
      ),
    };
    const sockets: string[] = [];
    TestBed.configureTestingModule({
      providers: [
        { provide: GameserversApi, useValue: api },
        { provide: GAMESERVERS_SETTINGS, useValue: DEFAULT_GAMESERVERS_SETTINGS },
        {
          provide: GAMESERVER_SOCKET_FACTORY,
          useValue: (url: string) => {
            sockets.push(url);
            return {
              binaryType: 'blob',
              readyState: 0,
              send: vi.fn(),
              close: vi.fn(),
              onopen: null,
              onmessage: null,
              onclose: null,
              onerror: null,
            };
          },
        },
      ],
    });
    const fixture = TestBed.createComponent(GameserverConsole);
    fixture.componentRef.setInput('instanceId', 'gs-1');
    fixture.detectChanges();
    return { fixture, sockets, resolve: (t: { ticket: string; path: string }) => resolveTicket(t) };
  }

  it('opens the socket once the ticket arrives', async () => {
    const { fixture, sockets, resolve } = setup();
    const done = fixture.componentInstance.connect();
    resolve({ ticket: 't1', path: '/ws/gameservers/console' });
    await done;
    expect(sockets.length).toBe(1);
    expect(sockets[0]).toContain('ticket=t1');
    fixture.destroy();
  });

  it('opens no socket when destroyed while the ticket is requested', async () => {
    const { fixture, sockets, resolve } = setup();
    const done = fixture.componentInstance.connect();
    fixture.destroy();
    resolve({ ticket: 't1', path: '/ws/gameservers/console' });
    await done;
    expect(sockets.length).toBe(0);
  });
});
