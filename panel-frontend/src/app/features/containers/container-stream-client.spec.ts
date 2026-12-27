import { DOCUMENT } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog } from 'zenit-ui';
import { StepUpCanceledError } from '../../shared/step-up/step-up';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import type { SocketLike } from '../terminal/terminal-connection';
import { ContainersApi } from './containers-api';
import { CONTAINERS_SETTINGS, DEFAULT_CONTAINERS_SETTINGS } from './containers-settings';
import { CONTAINER_SOCKET_FACTORY, ContainerStreamClient } from './container-stream-client';

class FakeSocket implements SocketLike {
  binaryType: BinaryType = 'blob';
  readyState = 1;
  sent: (string | Uint8Array)[] = [];
  close = vi.fn();
  onopen: ((ev: Event) => unknown) | null = null;
  onmessage: ((ev: MessageEvent) => unknown) | null = null;
  onclose: ((ev: CloseEvent) => unknown) | null = null;
  onerror: ((ev: Event) => unknown) | null = null;
  send(data: string | Uint8Array): void {
    this.sent.push(data);
  }
}

interface SetupOptions {
  stepUpResult?: boolean | undefined;
  logTicket?: () => Promise<{ ticket: string; path: string }>;
  execTicket?: (_s: string, _c: string, _p: unknown, signal?: AbortSignal) => Promise<{ ticket: string; path: string }>;
}

function setup(options: SetupOptions = {}) {
  const created: { url: string; socket: FakeSocket }[] = [];
  const socketFactory = vi.fn((url: string) => {
    const socket = new FakeSocket();
    created.push({ url, socket });
    return socket;
  });
  const dialog = {
    open: vi.fn((component: unknown) =>
      component === StepUpDialog ? { closed: of(options.stepUpResult) } : { closed: of(undefined) },
    ),
  };
  const api = {
    logTicket: vi.fn(options.logTicket ?? (async () => ({ ticket: 'log-tkt', path: '' }))),
    execTicket: vi.fn(options.execTicket ?? (async () => ({ ticket: 'exec-tkt', path: '' }))),
  };
  TestBed.configureTestingModule({
    providers: [
      { provide: ContainersApi, useValue: api },
      { provide: ZDialog, useValue: dialog },
      { provide: CONTAINERS_SETTINGS, useValue: DEFAULT_CONTAINERS_SETTINGS },
      { provide: CONTAINER_SOCKET_FACTORY, useValue: socketFactory },
    ],
  });
  const client = TestBed.inject(ContainerStreamClient);
  const loc = TestBed.inject(DOCUMENT).location;
  const proto = loc.protocol === 'https:' ? 'wss:' : 'ws:';
  const expectedBase = `${proto}//${loc.host}`;
  return { client, api, dialog, socketFactory, created, expectedBase };
}

describe('ContainerStreamClient', () => {
  it('opens a log stream using the fallback path and forwards output', async () => {
    const { client, api, created, expectedBase } = setup();
    const out: string[] = [];

    const stream = await client.openLogs(
      'srv-1',
      'ctr-1',
      { tailLines: 100, timestamps: true },
      (data) => out.push(new TextDecoder().decode(data)),
    );

    expect(api.logTicket).toHaveBeenCalledWith('srv-1', 'ctr-1', {
      tailLines: 100,
      timestamps: true,
    });
    expect(created).toHaveLength(1);
    expect(created[0].url).toBe(
      `${expectedBase}${DEFAULT_CONTAINERS_SETTINGS.streams.logsPath}?ticket=log-tkt`,
    );
    created[0].socket.onopen?.(new Event('open'));
    created[0].socket.onmessage?.({
      data: new TextEncoder().encode('line1\n').buffer,
    } as MessageEvent);
    expect(out).toEqual(['line1\n']);
    expect(stream.state()).toBe('open');
  });

  it('prefers the ticket path over defaults for logs and exec', async () => {
    const { client, created, expectedBase } = setup({
      logTicket: async () => ({ ticket: 'a b', path: '/ws/custom/logs' }),
      execTicket: async () => ({ ticket: 'c/d', path: '/ws/custom/exec' }),
    });

    await client.openLogs('srv-1', 'ctr-1', { tailLines: 50, timestamps: false }, () => undefined);
    await client.openExec(
      'srv-1',
      'ctr-1',
      { command: ['/bin/sh'], user: '', cols: 80, rows: 24 },
      () => undefined,
      100,
    );

    expect(created[0].url).toBe(`${expectedBase}/ws/custom/logs?ticket=a%20b`);
    expect(created[1].url).toBe(`${expectedBase}/ws/custom/exec?ticket=c%2Fd`);
  });

  it('wraps openExec in StepUp, retries once on verification, and passes maxSize', async () => {
    let calls = 0;
    const { client, dialog, api, created, expectedBase } = setup({
      stepUpResult: true,
      execTicket: async () => {
        calls++;
        if (calls === 1) {
          throw new ConnectError('fresh second factor required: exec', Code.PermissionDenied);
        }
        return { ticket: 'retry-tkt', path: '' };
      },
    });

    const stream = await client.openExec(
      'srv-1',
      'ctr-1',
      { command: ['/bin/sh'], user: 'app', cols: 80, rows: 24 },
      () => undefined,
      120,
    );

    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(api.execTicket).toHaveBeenCalledTimes(2);
    expect(created[0].url).toBe(
      `${expectedBase}${DEFAULT_CONTAINERS_SETTINGS.streams.execPath}?ticket=retry-tkt`,
    );
    created[0].socket.onopen?.(new Event('open'));
    expect(stream.resize(120, 40)).toBe(true);
    expect(stream.resize(121, 40)).toBe(false);
  });

  it('throws StepUpCanceledError without opening a socket when StepUp is canceled', async () => {
    const { client, dialog, api, socketFactory } = setup({
      stepUpResult: undefined,
      execTicket: async () => {
        throw new ConnectError('fresh second factor required: exec', Code.PermissionDenied);
      },
    });

    await expect(
      client.openExec(
        'srv-1',
        'ctr-1',
        { command: ['/bin/sh'], user: '', cols: 80, rows: 24 },
        () => undefined,
        500,
      ),
    ).rejects.toBeInstanceOf(StepUpCanceledError);
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(api.execTicket).toHaveBeenCalledTimes(1);
    expect(socketFactory).not.toHaveBeenCalled();
  });

  it('passes non-MFA ticket errors unchanged without opening StepUp', async () => {
    const err = new ConnectError('role too low', Code.PermissionDenied);
    const { client, dialog, socketFactory } = setup({
      execTicket: async () => {
        throw err;
      },
    });

    await expect(
      client.openExec(
        'srv-1',
        'ctr-1',
        { command: ['/bin/sh'], user: '', cols: 80, rows: 24 },
        () => undefined,
        500,
      ),
    ).rejects.toBe(err);
    expect(dialog.open).not.toHaveBeenCalled();
    expect(socketFactory).not.toHaveBeenCalled();
  });

  it('aborts with AbortError and skips WebSocket creation if signal aborts while requesting ticket', async () => {
    const ac = new AbortController();
    const { client, socketFactory } = setup({
      execTicket: async () => {
        ac.abort();
        return { ticket: 'late-tkt', path: '/ws/containers/exec' };
      },
    });

    await expect(
      client.openExec(
        'srv-1',
        'ctr-1',
        { command: ['/bin/sh'], user: '', cols: 80, rows: 24 },
        () => undefined,
        500,
        ac.signal,
      ),
    ).rejects.toMatchObject({ name: 'AbortError' });
    expect(socketFactory).not.toHaveBeenCalled();
  });

  it('rejects invalid WebSocket paths returned by the panel', async () => {
    const { client, socketFactory } = setup({
      execTicket: async () => ({ ticket: 'tkt', path: 'https://evil.example/ws' }),
    });

    await expect(
      client.openExec(
        'srv-1',
        'ctr-1',
        { command: ['/bin/sh'], user: '', cols: 80, rows: 24 },
        () => undefined,
        500,
      ),
    ).rejects.toThrow(/invalid WebSocket path/);
    expect(socketFactory).not.toHaveBeenCalled();
  });
});
