import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { Code, ConnectError } from '@connectrpc/connect';
import type { SocketLike } from '../terminal/terminal-connection';
import { TEXTE } from '../../i18n/texte';
import { ContainerLogs } from './container-logs';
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
  emit(text: string): void {
    this.onmessage?.({ data: new TextEncoder().encode(text).buffer } as MessageEvent);
  }
  serverClose(code: number, reason = ''): void {
    this.readyState = 3;
    this.onclose?.({ code, reason } as CloseEvent);
  }
}

interface PendingOpen {
  serverId: string;
  containerId: string;
  params: { tailLines: number; timestamps: boolean };
  output: (data: Uint8Array) => void;
  resolve(stream: ContainerStream): void;
  reject(err: unknown): void;
}

function makeStream(output: (data: Uint8Array) => void): {
  stream: ContainerStream;
  socket: FakeSocket;
} {
  const socket = new FakeSocket();
  const stream = TestBed.runInInjectionContext(
    () => new ContainerStream(() => socket, 'wss://x/ws/containers/logs?ticket=t', output),
  );
  return { stream, socket };
}

function setup(maxLines = DEFAULT_CONTAINERS_SETTINGS.streams.maxLines) {
  const pending: PendingOpen[] = [];
  const client = {
    openLogs: vi.fn(
      (
        serverId: string,
        containerId: string,
        params: { tailLines: number; timestamps: boolean },
        output: (data: Uint8Array) => void,
      ) =>
        new Promise<ContainerStream>((resolve, reject) => {
          pending.push({ serverId, containerId, params, output, resolve, reject });
        }),
    ),
  };
  TestBed.configureTestingModule({
    providers: [
      { provide: ContainerStreamClient, useValue: client },
      {
        provide: CONTAINERS_SETTINGS,
        useValue: {
          ...DEFAULT_CONTAINERS_SETTINGS,
          streams: { ...DEFAULT_CONTAINERS_SETTINGS.streams, maxLines },
        },
      },
    ],
  });
  const fixture = TestBed.createComponent(ContainerLogs);
  fixture.componentRef.setInput('serverId', 'srv-1');
  fixture.componentRef.setInput('containerId', 'ctr-1');
  fixture.componentRef.setInput('containerName', 'web');
  fixture.detectChanges();
  return { fixture, el: fixture.nativeElement as HTMLElement, client, pending };
}

async function flushStart(
  fixture: ComponentFixture<ContainerLogs>,
  pending: PendingOpen,
): Promise<FakeSocket> {
  const { stream, socket } = makeStream(pending.output);
  pending.resolve(stream);
  await fixture.whenStable();
  fixture.detectChanges();
  return socket;
}

describe('ContainerLogs', () => {
  const T = TEXTE.container.logs;

  it('starts in idle empty state without badge or stop button', () => {
    const { el } = setup();
    expect(el.textContent).toContain(T.leer);
    expect(el.querySelector('[data-testid="ct-logs-state"]')).toBeNull();
    expect(el.textContent).not.toContain(T.anhalten);
  });

  it('streams chunks, splits lines across packets, parses timestamps/priorities, and shows count', async () => {
    const { fixture, el, pending } = setup();
    const starting = fixture.componentInstance.start();
    const socket = await flushStart(fixture, pending[0]);
    await starting;

    expect(pending[0].serverId).toBe('srv-1');
    expect(pending[0].containerId).toBe('ctr-1');
    expect(pending[0].params).toEqual({
      tailLines: DEFAULT_CONTAINERS_SETTINGS.streams.defaultTail,
      timestamps: DEFAULT_CONTAINERS_SETTINGS.streams.timestamps,
    });

    socket.open();
    socket.emit('2026-12-07T12:00:00Z first ');
    socket.emit('line\nWARNING: careful\n\u001b[31merror boom\u001b[0m\ntrailing');
    fixture.detectChanges();

    expect(el.querySelector('[data-testid="ct-logs-state"]')?.textContent?.trim()).toBe(T.laeuft);
    expect(el.textContent).toContain(T.zeilenAnzahl(3));
    const lines = [...el.querySelectorAll('[data-testid="log-line"]')].map((n) => n.textContent);
    expect(lines).toHaveLength(3);
    expect(lines[0]).toContain('first line');
    expect(lines[1]).toContain('WARNING: careful');
    expect(lines[2]).toContain('error boom');
    expect(el.textContent).not.toContain('trailing');

    // Stopping flushes the incomplete last line and suppresses the end alert.
    const stopBtn = [...el.querySelectorAll('button')].find((b) =>
      b.textContent?.includes(T.anhalten),
    ) as HTMLButtonElement;
    stopBtn.click();
    fixture.detectChanges();

    expect(socket.close).toHaveBeenCalledWith(1000);
    expect(el.querySelector('[data-testid="ct-logs-state"]')?.textContent?.trim()).toBe(T.beendet);
    expect(el.textContent).toContain(T.zeilenAnzahl(4));
    expect(el.textContent).toContain('trailing');
    expect(el.querySelector('z-alert')).toBeNull();
  });

  it('passes updated tail and timestamps options and ignores duplicate starts while requesting', async () => {
    const { fixture, el, client, pending } = setup();
    const select = el.querySelector('#ct-logs-tail') as HTMLSelectElement;
    select.value = '100';
    select.dispatchEvent(new Event('change'));
    const checkbox = el.querySelector('z-checkbox input[type="checkbox"]') as HTMLInputElement;
    checkbox.click();
    fixture.detectChanges();

    const first = fixture.componentInstance.start();
    const second = fixture.componentInstance.start();
    expect(client.openLogs).toHaveBeenCalledTimes(1);
    expect(pending[0].params).toEqual({ tailLines: 100, timestamps: false });

    const socket = await flushStart(fixture, pending[0]);
    await Promise.all([first, second]);
    expect(socket.close).not.toHaveBeenCalled();
  });

  it('caps stored lines at streams.maxLines', async () => {
    const { fixture, el, pending } = setup(2);
    const starting = fixture.componentInstance.start();
    const socket = await flushStart(fixture, pending[0]);
    await starting;

    socket.open();
    socket.emit('one\ntwo\nthree\nfour\n');
    fixture.detectChanges();

    expect(el.textContent).toContain(T.zeilenAnzahl(2));
    expect(el.textContent).not.toContain('one');
    expect(el.textContent).not.toContain('two');
    expect(el.textContent).toContain('three');
    expect(el.textContent).toContain('four');
  });

  it('shows warning alert on mid-stream error close and info alert on normal server close', async () => {
    const { fixture, el, pending } = setup();
    const starting = fixture.componentInstance.start();
    const socket = await flushStart(fixture, pending[0]);
    await starting;

    socket.open();
    socket.emit('partial');
    socket.serverClose(4006);
    fixture.detectChanges();

    expect(el.textContent).toContain('partial');
    expect(el.textContent).toContain(TEXTE.container.ende.agentFehler);
    const warningAlert = el.querySelector('z-alert');
    expect(warningAlert).not.toBeNull();

    // Restart closes old stream, resets entries, and shows info alert on normal server close.
    const restart = fixture.componentInstance.start();
    const nextSocket = await flushStart(fixture, pending[1]);
    await restart;
    expect(el.textContent).not.toContain('partial');
    nextSocket.open();
    nextSocket.emit('ok\n');
    nextSocket.serverClose(1000);
    fixture.detectChanges();
    expect(el.textContent).toContain('ok');
    expect(el.textContent).toContain(TEXTE.container.ende.normal);
  });

  it('shows error alert with raw detail when openLogs fails and allows retry', async () => {
    const { fixture, el, pending } = setup();
    const failed = fixture.componentInstance.start();
    pending[0].reject(new ConnectError('agent offline detail', Code.Unavailable));
    await failed;
    fixture.detectChanges();

    expect(el.textContent).toContain(T.fehler);
    expect(el.textContent).toContain(TEXTE.container.fehler.offline);
    expect(el.textContent).toContain('agent offline detail');

    const retry = fixture.componentInstance.start();
    await flushStart(fixture, pending[1]);
    await retry;
    expect(el.querySelector('z-alert')).toBeNull();
  });

  it('closes an active stream on destroy', async () => {
    const { fixture, pending } = setup();
    const starting = fixture.componentInstance.start();
    const socket = await flushStart(fixture, pending[0]);
    await starting;

    fixture.destroy();
    expect(socket.close).toHaveBeenCalledWith(1000);
  });

  it('closes a late-resolving stream when destroyed while openLogs is pending', async () => {
    const { fixture, pending } = setup();
    const starting = fixture.componentInstance.start();
    fixture.destroy();

    const { stream, socket } = makeStream(pending[0].output);
    pending[0].resolve(stream);
    await starting;

    expect(socket.close).toHaveBeenCalledWith(1000);
  });
});
