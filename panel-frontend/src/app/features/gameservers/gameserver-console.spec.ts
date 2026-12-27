import { TestBed } from '@angular/core/testing';
import { GameserversApi } from './gameservers-api';
import { GAMESERVER_SOCKET_FACTORY, GameserverConsole } from './gameserver-console';
import { GAMESERVERS_SETTINGS, DEFAULT_GAMESERVERS_SETTINGS } from './gameservers-settings';

interface PendingTicket {
  readonly signal?: AbortSignal;
  resolve(t: { ticket: string; path: string }): void;
  reject(err: unknown): void;
}

interface FakeSocket {
  readonly url: string;
  binaryType: BinaryType;
  readyState: number;
  send: ReturnType<typeof vi.fn>;
  close: ReturnType<typeof vi.fn>;
  onopen: ((ev: Event) => unknown) | null;
  onmessage: ((ev: MessageEvent) => unknown) | null;
  onclose: ((ev: CloseEvent) => unknown) | null;
  onerror: ((ev: Event) => unknown) | null;
}

describe('GameserverConsole', () => {
  function setup() {
    const pending: PendingTicket[] = [];
    let resolveCommand: (out: string) => void = () => undefined;
    const api = {
      consoleTicket: vi.fn(
        (_id: string, _tail: number, signal?: AbortSignal) =>
          new Promise<{ ticket: string; path: string }>((resolve, reject) => {
            pending.push({ signal, resolve, reject });
          }),
      ),
      sendCommand: vi.fn(
        () =>
          new Promise<string>((resolve) => {
            resolveCommand = resolve;
          }),
      ),
    };
    const sockets: FakeSocket[] = [];
    TestBed.configureTestingModule({
      providers: [
        { provide: GameserversApi, useValue: api },
        { provide: GAMESERVERS_SETTINGS, useValue: DEFAULT_GAMESERVERS_SETTINGS },
        {
          provide: GAMESERVER_SOCKET_FACTORY,
          useValue: (url: string) => {
            const s: FakeSocket = {
              url,
              binaryType: 'blob',
              readyState: 0,
              send: vi.fn(),
              close: vi.fn(),
              onopen: null,
              onmessage: null,
              onclose: null,
              onerror: null,
            };
            sockets.push(s);
            return s;
          },
        },
      ],
    });
    const fixture = TestBed.createComponent(GameserverConsole);
    fixture.componentRef.setInput('instanceId', 'gs-1');
    fixture.detectChanges();
    return {
      fixture,
      api,
      pending,
      sockets,
      resolveCommand: (out: string) => resolveCommand(out),
      resolve: (t: { ticket: string; path: string }, idx = pending.length - 1) =>
        pending[idx].resolve(t),
    };
  }

  it('opens the socket once the ticket arrives', async () => {
    const { fixture, sockets, resolve } = setup();
    const done = fixture.componentInstance.connect();
    resolve({ ticket: 't1', path: '/ws/gameservers/console' });
    await done;
    expect(sockets.length).toBe(1);
    expect(sockets[0].url).toContain('ticket=t1');
    fixture.destroy();
  });

  it('opens no socket when destroyed while the ticket is requested', async () => {
    const { fixture, pending, sockets, resolve } = setup();
    const done = fixture.componentInstance.connect();
    fixture.destroy();
    expect(pending[0].signal?.aborted).toBe(true);
    resolve({ ticket: 't1', path: '/ws/gameservers/console' });
    await done;
    expect(sockets.length).toBe(0);
  });

  it('ignores double-click connect calls so no orphaned socket is leaked', async () => {
    const { fixture, api, sockets, resolve } = setup();
    const first = fixture.componentInstance.connect();
    fixture.detectChanges();
    const button = (fixture.nativeElement as HTMLElement).querySelector(
      'button',
    ) as HTMLButtonElement;
    expect(button.disabled).toBe(true);

    const second = fixture.componentInstance.connect();
    expect(api.consoleTicket).toHaveBeenCalledTimes(1);

    resolve({ ticket: 't1', path: '/ws/gameservers/console' });
    await Promise.all([first, second]);
    expect(sockets.length).toBe(1);
    expect(sockets[0].close).not.toHaveBeenCalled();
    fixture.destroy();
  });

  it('closes a connecting socket on destroy', async () => {
    const { fixture, sockets, resolve } = setup();
    const done = fixture.componentInstance.connect();
    resolve({ ticket: 't1', path: '/ws/gameservers/console' });
    await done;
    expect(sockets.length).toBe(1);
    fixture.destroy();
    expect(sockets[0].close).toHaveBeenCalledWith(1000);
  });

  it('cancels a pending ticket on disconnect and ignores late ticket/error', async () => {
    const { fixture, pending, sockets, resolve } = setup();
    const first = fixture.componentInstance.connect();
    fixture.componentInstance.disconnect();
    expect(pending[0].signal?.aborted).toBe(true);

    resolve({ ticket: 'stale', path: '/ws/gameservers/console' }, 0);
    await first;
    expect(sockets.length).toBe(0);
    fixture.detectChanges();
    expect((fixture.nativeElement as HTMLElement).textContent).not.toContain('stale');

    const second = fixture.componentInstance.connect();
    resolve({ ticket: 'fresh', path: '/ws/gameservers/console' }, 1);
    await second;
    expect(sockets.length).toBe(1);
    expect(sockets[0].url).toContain('ticket=fresh');
    fixture.destroy();
  });

  it('disconnects and resets state when instanceId changes', async () => {
    const { fixture, sockets, pending, resolve, resolveCommand } = setup();
    const open = fixture.componentInstance.connect();
    resolve({ ticket: 't1', path: '/ws/gameservers/console' }, 0);
    await open;
    expect(sockets.length).toBe(1);

    const cmd = fixture.componentInstance.send('status');
    fixture.componentRef.setInput('instanceId', 'gs-2');
    fixture.detectChanges();
    expect(sockets[0].close).toHaveBeenCalledWith(1000);

    resolveCommand('from-gs-1');
    await cmd;
    expect((fixture.nativeElement as HTMLElement).textContent).not.toContain('from-gs-1');

    const next = fixture.componentInstance.connect();
    fixture.componentRef.setInput('instanceId', 'gs-3');
    fixture.detectChanges();
    expect(pending[1].signal?.aborted).toBe(true);
    pending[1].resolve({ ticket: 't2', path: '/ws/gameservers/console' });
    await next;
    expect(sockets.length).toBe(1);
    fixture.destroy();
  });
});
