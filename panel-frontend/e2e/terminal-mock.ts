import type { Page, WebSocketRoute } from '@playwright/test';
import { ConnectFailure, ConnectStream, type ConnectHandler } from './connect-mock';
import { USER } from './services-mock';

/**
 * Mock data and handlers for the web terminal e2e tests (TerminalService and
 * the terminal WebSocket), on top of the generic Connect mock in
 * connect-mock.ts. Messages are in the proto3 JSON form.
 */

export const TERMINAL_SERVER = {
  id: 'srv-1',
  name: 'web-01',
  status: 'SERVER_STATUS_ONLINE',
  labels: { env: 'prod' },
  agentVersion: '0.1.0',
  lastSeenAt: new Date().toISOString(),
  createdAt: '2026-12-01T08:00:00Z',
  capabilities: { terminal: true, services: true },
};

/** A recorded session as ListSessions returns it. */
export function session(id: string, overrides: Record<string, unknown> = {}) {
  return {
    id,
    serverId: 'srv-1',
    serverName: 'web-01',
    userId: 'u1',
    username: 'admin',
    loginUser: 'root',
    clientIp: '203.0.113.7',
    startedAt: '2026-12-07T12:00:00Z',
    endedAt: '2026-12-07T12:05:30Z',
    exitCode: 0,
    endReason: 'exit',
    inputBytes: '120',
    outputBytes: '4096',
    recordingBytes: '8192',
    cols: 120,
    rows: 40,
    ...overrides,
  };
}

/** asciicast v2 recording served by GetRecording. */
export const RECORDING = [
  JSON.stringify({
    version: 2,
    width: 80,
    height: 24,
    timestamp: 1796644800,
    env: { TERM: 'xterm-256color' },
  }),
  JSON.stringify([0.2, 'o', 'root@web-01:~# ']),
  JSON.stringify([0.4, 'i', 'uptime\r']),
  JSON.stringify([0.5, 'o', 'uptime\r\n']),
  JSON.stringify([0.6, 'o', ' 12:00:00 up 3 days,  load average: 0.10\r\n']),
  JSON.stringify([0.8, 'o', 'root@web-01:~# ']),
  '',
].join('\n');

/** Requests the handlers received, for assertions. */
export interface TerminalCalls {
  tickets: Record<string, unknown>[];
  verifyTotp: number;
  listSessions: Record<string, unknown>[];
  recordings: Record<string, unknown>[];
}

/** Options of {@link terminalHandlers}. */
export interface TerminalMockOptions {
  /** Number of CreateTerminalTicket calls answered with "fresh second factor required" first. */
  freshMfaFirst?: number;
  /** Answer of CreateTerminalTicket instead of a ticket. */
  ticketFailure?: ConnectFailure;
}

/** Handlers for auth, the server and TerminalService. */
export function terminalHandlers(
  options: TerminalMockOptions,
  calls: TerminalCalls,
): Record<string, ConnectHandler> {
  let signedIn = false;
  let freshMfaLeft = options.freshMfaFirst ?? 0;
  let ticketNo = 0;
  return {
    'AuthService/Me': () =>
      signedIn ? { user: USER } : new ConnectFailure('unauthenticated', 'no session', 401),
    'AuthService/Login': () => ({ mfaRequired: true }),
    'AuthService/VerifyTotp': () => {
      if (signedIn) {
        calls.verifyTotp++;
      }
      signedIn = true;
      return { user: USER };
    },
    'ServerService/ListServers': () => ({ servers: [TERMINAL_SERVER] }),
    'ServerService/GetServer': () => ({ server: TERMINAL_SERVER }),
    'MetricsService/GetLatest': () => ({ latest: {} }),
    'MetricsService/QueryRange': () => ({ series: [] }),
    'MetricsService/WatchLatest': () => new ConnectStream([]),
    'TerminalService/CreateTerminalTicket': (body) => {
      calls.tickets.push(body as Record<string, unknown>);
      if (freshMfaLeft > 0) {
        freshMfaLeft--;
        return new ConnectFailure(
          'permission_denied',
          'fresh second factor required: verify your TOTP code again',
          403,
        );
      }
      if (options.ticketFailure) {
        return options.ticketFailure;
      }
      ticketNo++;
      return {
        ticket: `ticket-${ticketNo}`,
        expiresAt: new Date(Date.now() + 30_000).toISOString(),
        websocketPath: '/ws/terminal',
      };
    },
    'TerminalService/ListSessions': (body) => {
      calls.listSessions.push((body ?? {}) as Record<string, unknown>);
      return {
        sessions: [
          session('sess-2', {
            endedAt: undefined,
            exitCode: undefined,
            endReason: '',
            startedAt: new Date().toISOString(),
          }),
          session('sess-1'),
        ],
        nextPageToken: '',
      };
    },
    'TerminalService/GetRecording': (body) => {
      calls.recordings.push(body as Record<string, unknown>);
      const data = Buffer.from(RECORDING, 'utf8');
      const half = Math.floor(data.length / 2);
      return new ConnectStream([
        { data: data.subarray(0, half).toString('base64') },
        { data: data.subarray(half).toString('base64') },
      ]);
    },
  };
}

/** What the fake panel side of the terminal WebSocket saw. */
export interface FakeTerminalServer {
  /** URLs of the WebSocket connections, in order. */
  urls: string[];
  /** Binary input of the browser, decoded as UTF-8. */
  inputs: string[];
  /** Control messages (text frames) of the browser, parsed. */
  controls: Record<string, unknown>[];
  /** The route of the newest connection, to push output or close it. */
  current(): WebSocketRoute;
}

/**
 * Mocks `/ws/terminal` with page.routeWebSocket: answers `ready`, a prompt,
 * and echoes every input line (like a PTY with echo on). Typing "exit\r"
 * ends the shell with exit code 0.
 */
export async function mockTerminalSocket(page: Page): Promise<FakeTerminalServer> {
  const fake: FakeTerminalServer & { routes: WebSocketRoute[] } = {
    urls: [],
    inputs: [],
    controls: [],
    routes: [],
    current() {
      const route = this.routes.at(-1);
      if (!route) {
        throw new Error('no WebSocket connection yet');
      }
      return route;
    },
  };
  await page.routeWebSocket(/\/ws\/terminal/, (ws) => {
    fake.urls.push(ws.url());
    fake.routes.push(ws);
    const n = fake.routes.length;
    let line = '';
    ws.onMessage((message) => {
      if (typeof message === 'string') {
        fake.controls.push(JSON.parse(message) as Record<string, unknown>);
        return;
      }
      const text = message.toString('utf8');
      fake.inputs.push(text);
      for (const ch of text) {
        if (ch === '\r') {
          ws.send(Buffer.from('\r\n'));
          if (line === 'exit') {
            ws.send(JSON.stringify({ type: 'exit', code: 0 }));
            ws.close({ code: 1000, reason: 'session ended' });
            return;
          }
          ws.send(Buffer.from(`${line ? `ran: ${line}\r\n` : ''}root@web-01:~# `));
          line = '';
        } else if (ch === '\x7f') {
          line = line.slice(0, -1);
          ws.send(Buffer.from('\b \b'));
        } else {
          line += ch;
          ws.send(Buffer.from(ch));
        }
      }
    });
    ws.send(JSON.stringify({ type: 'ready', session_id: `sess-live-${n}` }));
    ws.send(Buffer.from('Linux web-01 6.12.0-1-amd64\r\nroot@web-01:~# '));
  });
  return fake;
}
