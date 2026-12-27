import { TestBed } from '@angular/core/testing';
import { Code, ConnectError } from '@connectrpc/connect';
import { TEXTE } from '../../i18n/texte';
import { StepUpCanceledError } from '../../shared/step-up/step-up';
import type { SocketLike } from '../terminal/terminal-connection';
import { DEFAULT_TERMINAL_SETTINGS, TERMINAL_SETTINGS } from '../terminal/terminal-settings';
import { ContainerExec } from './container-exec';
import { ContainerStream } from './container-stream';
import { ContainerStreamClient } from './container-stream-client';
import { CONTAINERS_SETTINGS, DEFAULT_CONTAINERS_SETTINGS } from './containers-settings';

class FakeSocket implements SocketLike {
  binaryType: BinaryType = 'blob';
  readyState = 0;
  close = vi.fn();
  send = vi.fn();
  onopen: ((ev: Event) => unknown) | null = null;
  onmessage: ((ev: MessageEvent) => unknown) | null = null;
  onclose: ((ev: CloseEvent) => unknown) | null = null;
  onerror: ((ev: Event) => unknown) | null = null;

  open(): void {
    this.readyState = 1;
    this.onopen?.(new Event('open'));
  }
  serverClose(code: number, reason = ''): void {
    this.readyState = 3;
    this.onclose?.({ code, reason } as CloseEvent);
  }
  exitMessage(code: number, error = ''): void {
    this.onmessage?.({ data: JSON.stringify({ type: 'exit', code, error }) } as MessageEvent);
  }
}

interface PendingExec {
  readonly params: { command: readonly string[]; user: string; cols: number; rows: number };
  readonly signal?: AbortSignal;
  resolve(stream: ContainerStream): void;
  reject(err: unknown): void;
}

function makeStream(socket = new FakeSocket()): { stream: ContainerStream; socket: FakeSocket } {
  const stream = TestBed.runInInjectionContext(
    () => new ContainerStream(() => socket, 'wss://x/ws/containers/exec?ticket=t', () => undefined),
  );
  return { stream, socket };
}

function setup() {
  const pending: PendingExec[] = [];
  const client = {
    openExec: vi.fn(
      (
        _serverId: string,
        _containerId: string,
        params: { command: readonly string[]; user: string; cols: number; rows: number },
        _output: unknown,
        _maxSize: number,
        signal?: AbortSignal,
      ) =>
        new Promise<ContainerStream>((resolve, reject) => {
          pending.push({ params, signal, resolve, reject });
        }),
    ),
  };
  TestBed.configureTestingModule({
    providers: [
      { provide: ContainerStreamClient, useValue: client },
      { provide: CONTAINERS_SETTINGS, useValue: DEFAULT_CONTAINERS_SETTINGS },
      { provide: TERMINAL_SETTINGS, useValue: DEFAULT_TERMINAL_SETTINGS },
    ],
  });
  const fixture = TestBed.createComponent(ContainerExec);
  fixture.componentRef.setInput('serverId', 'srv-1');
  fixture.componentRef.setInput('containerId', 'ctr-1');
  fixture.componentRef.setInput('containerName', 'web');
  fixture.detectChanges();
  return { fixture, el: fixture.nativeElement as HTMLElement, client, pending };
}

describe('ContainerExec', () => {
  const T = TEXTE.container.terminal;

  it('allows canceling a hanging WebSocket handshake and closes the socket', async () => {
    const { fixture, el, pending } = setup();
    const connecting = fixture.componentInstance.connect();
    const { stream, socket } = makeStream();
    pending[0].resolve(stream);
    await connecting;
    fixture.detectChanges();

    expect(stream.state()).toBe('connecting');
    const cancelBtn = el.querySelector('[data-testid="ct-exec-cancel"]') as HTMLButtonElement;
    expect(cancelBtn).not.toBeNull();
    expect(cancelBtn.disabled).toBe(false);
    expect(cancelBtn.textContent).toContain('Abbrechen');

    cancelBtn.click();
    fixture.detectChanges();
    expect(socket.close).toHaveBeenCalledWith(1000);
    expect(stream.state()).toBe('ended');
    expect(el.querySelector('form')).not.toBeNull();
    fixture.destroy();
  });

  it('aborts a pending ticket request on cancel and closes any late stream without error', async () => {
    const { fixture, el, pending } = setup();
    const connecting = fixture.componentInstance.connect();
    fixture.detectChanges();

    const cancelBtn = el.querySelector('[data-testid="ct-exec-cancel"]') as HTMLButtonElement;
    expect(cancelBtn).not.toBeNull();
    expect(cancelBtn.disabled).toBe(false);
    cancelBtn.click();
    fixture.detectChanges();

    expect(pending[0].signal?.aborted).toBe(true);
    expect(el.querySelector('form')).not.toBeNull();

    const { stream, socket } = makeStream();
    pending[0].resolve(stream);
    await connecting;
    fixture.detectChanges();

    expect(socket.close).toHaveBeenCalledWith(1000);
    expect(el.querySelector('[data-testid="ct-exec-error"]')).toBeNull();
    fixture.destroy();
  });

  it('ignores rejection from a canceled ticket request', async () => {
    const { fixture, el, pending } = setup();
    const connecting = fixture.componentInstance.connect();
    fixture.detectChanges();

    (el.querySelector('[data-testid="ct-exec-cancel"]') as HTMLButtonElement).click();
    pending[0].reject(new Error('late abort failure'));
    await connecting;
    fixture.detectChanges();

    expect(el.querySelector('[data-testid="ct-exec-error"]')).toBeNull();
    fixture.destroy();
  });

  it('aborts pending request and closes late stream on destroy', async () => {
    const { fixture, pending } = setup();
    const connecting = fixture.componentInstance.connect();
    fixture.destroy();

    expect(pending[0].signal?.aborted).toBe(true);
    const { stream, socket } = makeStream();
    pending[0].resolve(stream);
    await connecting;
    expect(socket.close).toHaveBeenCalledWith(1000);
  });

  it('closes a hanging WebSocket handshake on destroy', async () => {
    const { fixture, pending } = setup();
    const connecting = fixture.componentInstance.connect();
    const { stream, socket } = makeStream();
    pending[0].resolve(stream);
    await connecting;

    fixture.destroy();
    expect(socket.close).toHaveBeenCalledWith(1000);
  });

  it('aborts pending handshake and closes socket when containerId changes', async () => {
    const { fixture, pending } = setup();
    const connecting = fixture.componentInstance.connect();
    const { stream, socket } = makeStream();
    pending[0].resolve(stream);
    await connecting;

    fixture.componentRef.setInput('containerId', 'ctr-2');
    fixture.detectChanges();
    expect(socket.close).toHaveBeenCalledWith(1000);

    const next = fixture.componentInstance.connect();
    fixture.componentRef.setInput('containerId', 'ctr-3');
    fixture.detectChanges();
    expect(pending[1].signal?.aborted).toBe(true);
    const late = makeStream();
    pending[1].resolve(late.stream);
    await next;
    expect(late.socket.close).toHaveBeenCalledWith(1000);
    fixture.destroy();
  });

  it('validates command and user inputs and refuses invalid connect attempts', async () => {
    const { fixture, el, client, pending } = setup();
    const userInput = el.querySelector('#ct-exec-user') as HTMLInputElement;
    userInput.value = 'bad user!';
    userInput.dispatchEvent(new Event('input'));
    fixture.detectChanges();

    expect(el.textContent).toContain(T.benutzerUngueltig);
    await fixture.componentInstance.connect();
    expect(client.openExec).not.toHaveBeenCalled();

    userInput.value = '1000:1000';
    userInput.dispatchEvent(new Event('input'));
    (fixture.componentInstance as unknown as { command: { set: (v: string) => void } }).command.set(
      'sh -c "id"',
    );
    fixture.detectChanges();
    expect(el.textContent).toContain(T.befehlUngueltig);
    await fixture.componentInstance.connect();
    expect(client.openExec).not.toHaveBeenCalled();

    (fixture.componentInstance as unknown as { command: { set: (v: string) => void } }).command.set(
      '/bin/bash -l',
    );
    fixture.detectChanges();
    const connecting = fixture.componentInstance.connect();
    expect(client.openExec).toHaveBeenCalledTimes(1);
    expect(pendingParams(client)).toMatchObject({ command: ['/bin/bash', '-l'], user: '1000:1000' });
    fixture.destroy();
    pending[0].reject(new Error('canceled'));
    await connecting;
  });

  it('shows info alert instead of error alert when Step-Up is canceled', async () => {
    const { fixture, el, pending } = setup();
    const connecting = fixture.componentInstance.connect();
    pending[0].reject(new StepUpCanceledError());
    await connecting;
    fixture.detectChanges();

    expect(el.querySelector('[data-testid="ct-exec-error"]')).toBeNull();
    expect(el.textContent).toContain(T.abgebrochen);
    expect(el.querySelector('[data-testid="ct-exec-status"]')?.textContent?.trim()).toBe(
      T.status.bereit,
    );
    fixture.destroy();
  });

  it('renders error alert for Connect errors and invalid WebSocket paths', async () => {
    const { fixture, el, pending } = setup();
    const first = fixture.componentInstance.connect();
    pending[0].reject(new ConnectError('forbidden detail', Code.PermissionDenied));
    await first;
    fixture.detectChanges();

    expect(el.querySelector('[data-testid="ct-exec-error"]')?.textContent).toContain(
      TEXTE.container.fehler.keineBerechtigung,
    );
    expect(el.querySelector('[data-testid="ct-exec-status"]')?.textContent?.trim()).toBe(
      T.status.fehler,
    );

    const second = fixture.componentInstance.connect();
    pending[1].reject(new Error('invalid WebSocket path: http://evil'));
    await second;
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="ct-exec-error"]')?.textContent).toContain(
      'invalid WebSocket path: http://evil',
    );
    fixture.destroy();
  });

  it('transitions open -> disconnect/exit -> reconnect and resets state on serverId change', async () => {
    const { fixture, el, pending } = setup();
    const connecting = fixture.componentInstance.connect();
    const { stream, socket } = makeStream();
    pending[0].resolve(stream);
    await connecting;
    socket.open();
    fixture.detectChanges();

    expect(el.querySelector('[data-testid="ct-exec-status"]')?.textContent?.trim()).toBe(
      T.status.verbunden,
    );
    expect(el.textContent).toContain(T.aufzeichnung);
    expect(el.querySelector('[data-testid="ct-exec-disconnect"]')).not.toBeNull();

    socket.exitMessage(2, 'command failed');
    socket.serverClose(1000);
    fixture.detectChanges();

    expect(el.querySelector('[data-testid="ct-exec-status"]')?.textContent?.trim()).toBe(
      T.status.beendet,
    );
    expect(el.textContent).toContain(TEXTE.container.ende.fehler('command failed'));
    expect(el.textContent).toContain(T.erneut);

    fixture.componentRef.setInput('serverId', 'srv-2');
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="ct-exec-status"]')?.textContent?.trim()).toBe(
      T.status.bereit,
    );
    expect(el.textContent).not.toContain('command failed');
    fixture.destroy();
  });
});

function pendingParams(client: { openExec: ReturnType<typeof vi.fn> }): unknown {
  return client.openExec.mock.calls[0][2];
}

