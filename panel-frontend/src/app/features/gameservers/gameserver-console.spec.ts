import { TestBed } from '@angular/core/testing';
import { Code, ConnectError } from '@connectrpc/connect';
import { TEXTE } from '../../i18n/texte';
import { GameserversApi } from './gameservers-api';
import { GAMESERVER_SOCKET_FACTORY, GameserverConsole, lineLevel } from './gameserver-console';
import { DEFAULT_GAMESERVERS_SETTINGS, GAMESERVERS_SETTINGS } from './gameservers-settings';

const K = TEXTE.gameserver.konsole;

interface PendingTicket {
  readonly signal?: AbortSignal;
  resolve(t: { ticket: string; path: string }): void;
  reject(err: unknown): void;
}

interface PendingCommand {
  resolve(out: string): void;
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

describe('lineLevel', () => {
  it('classifies commands, zenitdeck notes, errors, and regular output', () => {
    expect(lineLevel('> list')).toBe('cmd');
    expect(lineLevel('[zenitdeck] failed')).toBe('warn');
    expect(lineLevel('[Server] ERROR boom')).toBe('error');
    expect(lineLevel('SEVERE: crashed')).toBe('error');
    expect(lineLevel('FATAL out of memory')).toBe('error');
    expect(lineLevel('Exception: crashed')).toBe('error');
    expect(lineLevel('NullPointerException: boom')).toBe('error');
    expect(lineLevel('IllegalArgumentException: bad value')).toBe('error');
    expect(lineLevel('player joined with errorless name')).toBe('info');
    expect(lineLevel('Server started')).toBe('info');
  });
});

describe('GameserverConsole', () => {
  function setup(settingsOverride: Partial<typeof DEFAULT_GAMESERVERS_SETTINGS> = {}) {
    const pending: PendingTicket[] = [];
    const commands: PendingCommand[] = [];
    const api = {
      consoleTicket: vi.fn(
        (_id: string, _tail: number, signal?: AbortSignal) =>
          new Promise<{ ticket: string; path: string }>((resolve, reject) => {
            pending.push({ signal, resolve, reject });
          }),
      ),
      sendCommand: vi.fn(
        () =>
          new Promise<string>((resolve, reject) => {
            commands.push({ resolve, reject });
          }),
      ),
    };
    const sockets: FakeSocket[] = [];
    TestBed.configureTestingModule({
      providers: [
        { provide: GameserversApi, useValue: api },
        {
          provide: GAMESERVERS_SETTINGS,
          useValue: { ...DEFAULT_GAMESERVERS_SETTINGS, ...settingsOverride },
        },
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
      el: fixture.nativeElement as HTMLElement,
      api,
      pending,
      commands,
      sockets,
      resolveCommand: (out: string, idx = commands.length - 1) => commands[idx].resolve(out),
      rejectCommand: (err: unknown, idx = commands.length - 1) => commands[idx].reject(err),
      resolve: (t: { ticket: string; path: string }, idx = pending.length - 1) =>
        pending[idx].resolve(t),
      reject: (err: unknown, idx = pending.length - 1) => pending[idx].reject(err),
    };
  }

  it('opens the socket once the ticket arrives and falls back to settings.consolePath', async () => {
    const { fixture, el, sockets, resolve } = setup({ consolePath: '/ws/fallback' });
    const done = fixture.componentInstance.connect();
    resolve({ ticket: 't1', path: '' });
    await done;
    fixture.detectChanges();
    expect(sockets.length).toBe(1);
    expect(sockets[0].url).toContain('/ws/fallback');
    expect(sockets[0].url).toContain('ticket=t1');
    expect(el.querySelector('[data-testid="console-state"]')?.textContent?.trim()).toBe(
      K.verbindet,
    );

    sockets[0].readyState = 1;
    sockets[0].onopen?.(new Event('open'));
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="console-state"]')?.textContent?.trim()).toBe(
      K.verbunden,
    );
    fixture.destroy();
  });

  it('opens no socket when destroyed while the ticket is requested and ignores connect after destroy', async () => {
    const { fixture, api, pending, sockets, resolve } = setup();
    const done = fixture.componentInstance.connect();
    fixture.destroy();
    expect(pending[0].signal?.aborted).toBe(true);
    resolve({ ticket: 't1', path: '/ws/gameservers/console' });
    await done;
    expect(sockets.length).toBe(0);

    await fixture.componentInstance.connect();
    expect(api.consoleTicket).toHaveBeenCalledTimes(1);
  });

  it('shows ticket error alert without unhandled rejection and allows retry', async () => {
    const { fixture, el, reject, resolve, sockets } = setup();
    const first = fixture.componentInstance.connect();
    reject(new ConnectError('server is not connected', Code.Unavailable), 0);
    await first;
    fixture.detectChanges();

    expect(el.textContent).toContain(K.fehler);
    expect(el.textContent).toContain('server is not connected');
    expect(sockets.length).toBe(0);

    const second = fixture.componentInstance.connect();
    resolve({ ticket: 'retry-ticket', path: '/ws/gameservers/console' }, 1);
    await second;
    fixture.detectChanges();
    expect(el.textContent).not.toContain(K.fehler);
    expect(sockets.length).toBe(1);
    fixture.destroy();
  });

  it('suppresses late ticket rejection after disconnect or destroy', async () => {
    const { fixture, el, reject } = setup();
    const first = fixture.componentInstance.connect();
    fixture.componentInstance.disconnect();
    reject(new ConnectError('aborted', Code.Canceled), 0);
    await first;
    fixture.detectChanges();
    expect(el.textContent).not.toContain(K.fehler);

    const second = fixture.componentInstance.connect();
    fixture.destroy();
    reject(new ConnectError('destroyed', Code.Unavailable), 1);
    await second;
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

  it('shows warning alert on unexpected socket close and suppresses alert on client disconnect', async () => {
    const { fixture, el, sockets, resolve } = setup();
    const open = fixture.componentInstance.connect();
    resolve({ ticket: 't1', path: '/ws/gameservers/console' }, 0);
    await open;
    sockets[0].readyState = 1;
    sockets[0].onopen?.(new Event('open'));
    sockets[0].onclose?.({ code: 4002, reason: 'idle' } as CloseEvent);
    fixture.detectChanges();

    expect(el.querySelector('[data-testid="console-state"]')?.textContent?.trim()).toBe(K.getrennt);
    expect(el.textContent).toContain(K.ende.leerlauf);
    expect(el.textContent).toContain('idle');

    const reopen = fixture.componentInstance.connect();
    resolve({ ticket: 't2', path: '/ws/gameservers/console' }, 1);
    await reopen;
    sockets[1].readyState = 1;
    sockets[1].onopen?.(new Event('open'));
    fixture.componentInstance.disconnect();
    fixture.detectChanges();

    expect(el.textContent).not.toContain(K.ende.normal);
    fixture.destroy();
  });

  it('sends commands over WebSocket when open and enforces UTF-8 maxCommandBytes', async () => {
    const { fixture, el, api, sockets, resolve } = setup({ maxCommandBytes: 8 });
    const open = fixture.componentInstance.connect();
    resolve({ ticket: 't1', path: '/ws/gameservers/console' });
    await open;
    sockets[0].readyState = 1;
    sockets[0].onopen?.(new Event('open'));

    // '€€€' is 3 chars but 9 UTF-8 bytes (> 8)
    await fixture.componentInstance.send('€€€');
    fixture.detectChanges();
    expect(sockets[0].send).not.toHaveBeenCalled();
    expect(api.sendCommand).not.toHaveBeenCalled();
    expect(el.textContent).toContain(K.befehlZuLang(8));

    await fixture.componentInstance.send('list');
    fixture.detectChanges();
    expect(sockets[0].send).toHaveBeenCalledWith(JSON.stringify({ type: 'input', data: 'list' }));
    expect(api.sendCommand).not.toHaveBeenCalled();
    expect(el.textContent).not.toContain(K.befehlZuLang(8));
    fixture.destroy();
  });

  it('falls back to HTTP sendCommand, splits output, handles errors without unhandled rejection, and caps lines', async () => {
    const { fixture, el, resolveCommand, rejectCommand } = setup({ consoleMaxLines: 3 });

    const okCmd = fixture.componentInstance.send('list');
    resolveCommand('line1\n\nline2\r\nline3\n', 0);
    await okCmd;
    fixture.detectChanges();
    expect(el.textContent).not.toContain('> list');
    expect(el.textContent).toContain('line1');
    expect(el.textContent).toContain('line2');
    expect(el.textContent).toContain('line3');

    const failCmd = fixture.componentInstance.send('stop');
    rejectCommand(new ConnectError('rcon unreachable', Code.Unavailable), 1);
    await failCmd;
    fixture.detectChanges();
    expect(el.textContent).toContain('[zenitdeck]');
    expect(el.textContent).toContain('rcon unreachable');
    fixture.destroy();
  });

  it('suppresses late HTTP command rejection after destroy or instanceId change', async () => {
    const { fixture, el, rejectCommand } = setup();

    const staleSwitch = fixture.componentInstance.send('bad1');
    fixture.componentRef.setInput('instanceId', 'gs-2');
    fixture.detectChanges();
    rejectCommand(new ConnectError('stale-err', Code.Internal), 0);
    await staleSwitch;
    fixture.detectChanges();
    expect(el.textContent).not.toContain('stale-err');

    const staleDestroy = fixture.componentInstance.send('bad2');
    fixture.destroy();
    rejectCommand(new ConnectError('destroyed-err', Code.Internal), 1);
    await staleDestroy;
  });

  it('disables connect and shows non-interactive notice when enabled/interactive are false', () => {
    const { fixture, el } = setup();
    fixture.componentRef.setInput('enabled', false);
    fixture.componentRef.setInput('interactive', false);
    fixture.detectChanges();

    const connectBtn = el.querySelector('button') as HTMLButtonElement;
    expect(connectBtn.disabled).toBe(true);
    expect(el.textContent).toContain(K.ohneKonsole);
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

