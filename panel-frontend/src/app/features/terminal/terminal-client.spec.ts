import { DOCUMENT } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError } from '@connectrpc/connect';
import { CreateTerminalTicketResponseSchema } from '../../../gen/zenitdeck/api/v1/terminal_pb';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { TerminalApi } from './terminal-api';
import { TERMINAL_SOCKET_FACTORY, TerminalClient } from './terminal-client';
import { DEFAULT_TERMINAL_SETTINGS, TERMINAL_SETTINGS } from './terminal-settings';
import { fakeSocketFactory } from './testing';

function setup(
  options: {
    ticket?: () => Promise<unknown>;
    mfa?: (fn: () => Promise<unknown>) => Promise<unknown>;
  } = {},
) {
  const sockets = fakeSocketFactory();
  const api = {
    createTicket: vi.fn(
      options.ticket ??
        (() =>
          Promise.resolve(
            create(CreateTerminalTicketResponseSchema, {
              ticket: 'tk-1',
              websocketPath: '/ws/terminal',
            }),
          )),
    ),
  };
  const mfa = { run: vi.fn(options.mfa ?? ((fn: () => Promise<unknown>) => fn())) };
  TestBed.configureTestingModule({
    providers: [
      { provide: TerminalApi, useValue: api },
      { provide: StepUp, useValue: mfa },
      { provide: TERMINAL_SOCKET_FACTORY, useValue: sockets.factory },
      { provide: TERMINAL_SETTINGS, useValue: { ...DEFAULT_TERMINAL_SETTINGS, maxSize: 500 } },
      { provide: DOCUMENT, useValue: { location: { protocol: 'https:', host: 'panel.example' } } },
    ],
  });
  return { client: TestBed.inject(TerminalClient), api, mfa, sockets: sockets.sockets };
}

describe('TerminalClient', () => {
  it.each([
    { name: 'measured size', cols: 132, rows: 43, want: { cols: 132, rows: 43 } },
    {
      name: 'unmeasured falls back to the default',
      cols: 0,
      rows: 0,
      want: { cols: 80, rows: 24 },
    },
    { name: 'clamped to the maximum', cols: 9000, rows: 600, want: { cols: 500, rows: 500 } },
  ])('requests a ticket ($name) through StepUp and connects', async ({ cols, rows, want }) => {
    const { client, api, mfa, sockets } = setup();
    const conn = await client.open({
      serverId: 'srv-1',
      loginUser: 'deploy',
      cols,
      rows,
      output: () => undefined,
    });
    expect(mfa.run).toHaveBeenCalledTimes(1);
    expect(api.createTicket).toHaveBeenCalledWith({
      serverId: 'srv-1',
      loginUser: 'deploy',
      ...want,
    });
    expect(sockets).toHaveLength(1);
    expect(sockets[0].url).toBe('wss://panel.example/ws/terminal?ticket=tk-1');
    expect(conn.state()).toBe('connecting');
  });

  it('uses the configured path when the panel returns none', async () => {
    const { client, sockets } = setup({
      ticket: () => Promise.resolve(create(CreateTerminalTicketResponseSchema, { ticket: 'tk-2' })),
    });
    await client.open({
      serverId: 's',
      loginUser: '',
      cols: 80,
      rows: 24,
      output: () => undefined,
    });
    expect(sockets[0].url).toBe('wss://panel.example/ws/terminal?ticket=tk-2');
  });

  it('refuses a foreign WebSocket path', async () => {
    const { client, sockets } = setup({
      ticket: () =>
        Promise.resolve(
          create(CreateTerminalTicketResponseSchema, {
            ticket: 't',
            websocketPath: '//evil.example/x',
          }),
        ),
    });
    await expect(
      client.open({ serverId: 's', loginUser: '', cols: 80, rows: 24, output: () => undefined }),
    ).rejects.toThrow(/invalid WebSocket path/);
    expect(sockets).toHaveLength(0);
  });

  it('passes errors and a cancelled prompt through', async () => {
    const denied = new ConnectError('insufficient role', Code.PermissionDenied);
    const { client } = setup({ mfa: () => Promise.reject(denied) });
    await expect(
      client.open({ serverId: 's', loginUser: '', cols: 1, rows: 1, output: () => undefined }),
    ).rejects.toBe(denied);
    TestBed.resetTestingModule();
    const canceled = setup({ mfa: () => Promise.reject(new StepUpCanceledError()) });
    await expect(
      canceled.client.open({
        serverId: 's',
        loginUser: '',
        cols: 1,
        rows: 1,
        output: () => undefined,
      }),
    ).rejects.toBeInstanceOf(StepUpCanceledError);
  });
  it('forwards signal and avoids opening a socket if aborted after ticket creation', async () => {
    const controller = new AbortController();
    const { client, api, sockets } = setup({
      ticket: () => {
        controller.abort();
        return Promise.resolve(create(CreateTerminalTicketResponseSchema, { ticket: 'tk-abort' }));
      },
    });
    await expect(
      client.open({
        serverId: 's',
        loginUser: '',
        cols: 80,
        rows: 24,
        output: () => undefined,
        signal: controller.signal,
      }),
    ).rejects.toMatchObject({ name: 'AbortError' });
    expect(api.createTicket).toHaveBeenCalledWith(
      { serverId: 's', loginUser: '', cols: 80, rows: 24 },
      controller.signal,
    );
    expect(sockets).toHaveLength(0);
  });
});
