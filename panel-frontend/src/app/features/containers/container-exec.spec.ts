import { TestBed } from '@angular/core/testing';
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
}

interface PendingExec {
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
        _params: unknown,
        _output: unknown,
        _maxSize: number,
        signal?: AbortSignal,
      ) =>
        new Promise<ContainerStream>((resolve, reject) => {
          pending.push({ signal, resolve, reject });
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
});
