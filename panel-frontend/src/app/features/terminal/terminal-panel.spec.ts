import type { WritableSignal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError } from '@connectrpc/connect';
import { StepUpCanceledError } from '../../shared/step-up/step-up';
import { TerminalClient, type OpenParams } from './terminal-client';
import { TerminalConnection } from './terminal-connection';
import { TerminalPanel, endMessage } from './terminal-panel';
import { fakeSocketFactory } from './testing';
import { TEXTE } from '../../i18n/texte';

function setup(open?: (params: OpenParams) => Promise<TerminalConnection>) {
  const sockets = fakeSocketFactory();
  const calls: OpenParams[] = [];
  const client = {
    open: vi.fn(
      open ??
        ((params: OpenParams) => {
          calls.push(params);
          return Promise.resolve(
            new TerminalConnection(sockets.factory, 'wss://x/ws/terminal?ticket=t', {
              output: params.output,
            }),
          );
        }),
    ),
  };
  TestBed.configureTestingModule({ providers: [{ provide: TerminalClient, useValue: client }] });
  const fixture = TestBed.createComponent(TerminalPanel);
  fixture.componentRef.setInput('serverId', 'srv-1');
  fixture.componentRef.setInput('serverName', 'web-01');
  fixture.detectChanges();
  const el = fixture.nativeElement as HTMLElement;
  const status = () => el.querySelector('[data-testid="terminal-status"]')!.textContent ?? '';
  const button = (name: string) =>
    [...el.querySelectorAll('button')].find((b) => b.textContent?.trim().endsWith(name)) as
      HTMLButtonElement | undefined;
  const settle = async () => {
    await fixture.whenStable();
    fixture.detectChanges();
  };
  return { fixture, el, client, calls, sockets: sockets.sockets, status, button, settle };
}

describe('TerminalPanel', () => {
  it('connects, shows the recording notice, forwards input and disconnects', async () => {
    const { el, calls, sockets, status, button, settle } = setup();
    expect(status()).toContain('Nicht verbunden');
    button('Verbinden')!.click();
    await settle();
    expect(calls).toHaveLength(1);
    expect(calls[0]).toMatchObject({ serverId: 'srv-1', loginUser: '', cols: 80, rows: 24 });
    expect(status()).toContain('Verbindet');

    const socket = sockets[0];
    socket.open();
    socket.serverText({ type: 'ready', session_id: 'sess-1' });
    socket.serverBinary('root@web-01:~# ');
    await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));
    await settle();
    expect(status()).toContain('Verbunden');
    expect(el.querySelector('[data-testid="terminal-recording"]')?.textContent).toContain(
      TEXTE.terminal.status.aufzeichnung,
    );
    expect(el.querySelector('[data-testid="terminal-duration"]')?.textContent).toContain(
      'Dauer 0:00',
    );
    expect(el.querySelector('[data-testid="terminal-output"]')?.textContent).toContain(
      'root@web-01:~#',
    );

    const screen = el.querySelector<HTMLElement>('[data-testid="terminal-screen"]')!;
    screen.dispatchEvent(new KeyboardEvent('keydown', { key: 'l', cancelable: true }));
    screen.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', cancelable: true }));
    expect(socket.inputs).toEqual(['l', '\r']);

    button('Trennen')!.click();
    await settle();
    expect(socket.closeCalls).toEqual([{ code: 1000, reason: 'closed by user' }]);
    expect(el.querySelector('[data-testid="terminal-ended"]')?.textContent).toContain(
      TEXTE.terminal.ende.getrennt,
    );
    expect(button('Erneut verbinden')).toBeDefined();
    expect(el.querySelector('[data-testid="terminal-recording"]')).toBeNull();
  });

  it('shows the exit of the shell and reconnects with a new ticket', async () => {
    const { el, calls, sockets, button, settle } = setup();
    button('Verbinden')!.click();
    await settle();
    sockets[0].open();
    sockets[0].serverText({ type: 'ready', session_id: 's' });
    sockets[0].serverText({ type: 'exit', code: 0 });
    sockets[0].serverClose(1000, 'session ended');
    await settle();
    expect(el.querySelector('[data-testid="terminal-ended"]')?.textContent).toContain(
      'Exit-Code 0',
    );
    button('Erneut verbinden')!.click();
    await settle();
    expect(calls).toHaveLength(2);
    expect(sockets).toHaveLength(2);
  });

  it.each([
    { user: 'Root;rm', invalid: true },
    { user: '-x', invalid: true },
    { user: 'a'.repeat(33), invalid: true },
    { user: 'deploy', invalid: false },
    { user: 'svc_backup.1', invalid: false },
    { user: '', invalid: false },
  ])('login user "$user" invalid=$invalid', async ({ user, invalid }) => {
    const { fixture, el, client, button, settle } = setup();
    (fixture.componentInstance as unknown as { loginUser: WritableSignal<string> }).loginUser.set(
      user,
    );
    await settle();
    expect(el.textContent?.includes(TEXTE.terminal.anmeldung.benutzerUngueltig)).toBe(invalid);
    expect(button('Verbinden')!.disabled).toBe(invalid);
    await fixture.componentInstance.connect();
    expect(client.open).toHaveBeenCalledTimes(invalid ? 0 : 1);
  });

  it.each([
    {
      name: 'role',
      err: new ConnectError('insufficient role', Code.PermissionDenied),
      text: TEXTE.terminal.fehler.keineBerechtigung,
      testid: 'terminal-error',
    },
    {
      name: 'offline',
      err: new ConnectError('server is not connected', Code.Unavailable),
      text: TEXTE.terminal.fehler.offline,
      testid: 'terminal-error',
    },
  ])('shows ticket errors: $name', async ({ err, text, testid }) => {
    const { el, button, settle } = setup(() => Promise.reject(err));
    button('Verbinden')!.click();
    await settle();
    expect(el.querySelector(`[data-testid="${testid}"]`)?.textContent).toContain(text);
    expect(button('Erneut verbinden')).toBeDefined();
  });

  it('tells when the second factor prompt was cancelled', async () => {
    const { el, button, settle } = setup(() => Promise.reject(new StepUpCanceledError()));
    button('Verbinden')!.click();
    await settle();
    expect(el.textContent).toContain(TEXTE.terminal.ende.abgebrochen);
  });

  it('cancels a hanging WebSocket handshake and allows reconnecting', async () => {
    const { el, sockets, status, button, settle } = setup();
    button('Verbinden')!.click();
    await settle();
    expect(status()).toContain('Verbindet');

    const cancelBtn = el.querySelector<HTMLButtonElement>('[data-testid="terminal-disconnect"]')!;
    expect(cancelBtn).not.toBeNull();
    expect(cancelBtn.disabled).toBe(false);
    expect(cancelBtn.textContent).toContain('Abbrechen');

    cancelBtn.click();
    await settle();
    expect(sockets[0].closeCalls).toEqual([{ code: 1000, reason: 'closed by user' }]);
    expect(el.querySelector('[data-testid="terminal-ended"]')?.textContent).toContain(
      TEXTE.terminal.ende.getrennt,
    );
    expect(button('Erneut verbinden')).toBeDefined();
  });

  it('cancels an in-flight ticket request and closes any late connection', async () => {
    const sockets = fakeSocketFactory();
    let resolveOpen!: (conn: TerminalConnection) => void;
    let capturedSignal: AbortSignal | undefined;
    const { el, status, button, settle } = setup((params) => {
      capturedSignal = params.signal;
      return new Promise<TerminalConnection>((resolve) => {
        resolveOpen = resolve;
      });
    });
    button('Verbinden')!.click();
    await settle();
    expect(status()).toContain('Verbindet');

    const cancelBtn = el.querySelector<HTMLButtonElement>('[data-testid="terminal-disconnect"]')!;
    expect(cancelBtn.disabled).toBe(false);
    cancelBtn.click();
    await settle();
    expect(capturedSignal?.aborted).toBe(true);
    expect(status()).toContain('Nicht verbunden');

    const lateConn = new TerminalConnection(sockets.factory, 'wss://x/ws/terminal?ticket=late', {
      output: () => undefined,
    });
    resolveOpen(lateConn);
    await settle();
    expect(sockets.sockets[0].closeCalls).toEqual([{ code: 1000, reason: 'closed by user' }]);
    expect(status()).toContain('Nicht verbunden');
  });

  it('closes a hanging handshake and aborts an in-flight request on destroy', async () => {
    const first = setup();
    first.button('Verbinden')!.click();
    await first.settle();
    first.fixture.destroy();
    expect(first.sockets[0].closeCalls).toEqual([{ code: 1000, reason: 'closed by user' }]);

    TestBed.resetTestingModule();
    let capturedSignal: AbortSignal | undefined;
    const second = setup((params) => {
      capturedSignal = params.signal;
      return new Promise<TerminalConnection>(() => undefined);
    });
    second.button('Verbinden')!.click();
    await second.settle();
    second.fixture.destroy();
    expect(capturedSignal?.aborted).toBe(true);
  });

  it('pauses the duration ticker while hidden, updates on visible, and stops on disconnect', async () => {
    let visibilityState: DocumentVisibilityState = 'visible';
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => visibilityState,
    });
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'Date'] });
    vi.setSystemTime(new Date('2026-12-27T12:00:00Z'));
    try {
      const { el, sockets, button, settle } = setup();
      const duration = () =>
        el.querySelector('[data-testid="terminal-duration"]')?.textContent ?? '';

      button('Verbinden')!.click();
      await settle();
      sockets[0].open();
      sockets[0].serverText({ type: 'ready', session_id: 'sess-1' });
      await settle();
      expect(duration()).toContain('Dauer 0:00');

      await vi.advanceTimersByTimeAsync(2000);
      await settle();
      expect(duration()).toContain('Dauer 0:02');

      visibilityState = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.advanceTimersByTimeAsync(5000);
      await settle();
      expect(duration()).toContain('Dauer 0:02');

      visibilityState = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      await settle();
      expect(duration()).toContain('Dauer 0:07');

      const removeSpy = vi.spyOn(document, 'removeEventListener');
      button('Trennen')!.click();
      await settle();
      expect(removeSpy).toHaveBeenCalledWith('visibilitychange', expect.any(Function));

      await vi.advanceTimersByTimeAsync(3000);
      visibilityState = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      visibilityState = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      await settle();
      expect(duration()).toContain('Dauer 0:07');
    } finally {
      vi.useRealTimers();
      if (descriptor) {
        Object.defineProperty(document, 'visibilityState', descriptor);
      } else {
        delete (document as { visibilityState?: DocumentVisibilityState }).visibilityState;
      }
      vi.restoreAllMocks();
    }
  });
});

describe('endMessage', () => {
  const E = TEXTE.terminal.ende;
  it.each([
    { end: { reason: 'exit' as const, closeCode: 1000, exitCode: 2, detail: '' }, want: E.exit(2) },
    { end: { reason: 'normal' as const, closeCode: 1000, detail: '' }, want: E.normal },
    { end: { reason: 'client' as const, closeCode: 1000, detail: '' }, want: E.getrennt },
    { end: { reason: 'idle' as const, closeCode: 4002, detail: '' }, want: E.leerlauf },
    { end: { reason: 'maxDuration' as const, closeCode: 4003, detail: '' }, want: E.maxDauer },
    {
      end: { reason: 'recordingFailed' as const, closeCode: 4004, detail: '' },
      want: E.aufzeichnungFehler,
    },
    { end: { reason: 'rejected' as const, closeCode: 1006, detail: '' }, want: E.abgelehnt },
    { end: { reason: 'lost' as const, closeCode: 1006, detail: '' }, want: E.verloren },
    { end: { reason: 'sessionEnded' as const, closeCode: 4008, detail: '' }, want: E.sitzungBeendet },
  ])('$end.reason', ({ end, want }) => {
    expect(endMessage(end)).toBe(want);
  });
});
