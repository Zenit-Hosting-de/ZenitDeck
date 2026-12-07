import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  TerminalSessionSchema,
  type TerminalSession,
} from '../../../gen/zenitdeck/api/v1/terminal_pb';
import type { SocketLike } from './terminal-connection';

type Fields<T> = Partial<Omit<T, '$typeName'>>;

/**
 * In-memory WebSocket for tests: records what was sent and lets the test
 * play the panel side (`open`, `serverText`, `serverBinary`, `serverClose`).
 */
export class FakeSocket implements SocketLike {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSED = 3;

  binaryType: BinaryType = 'blob';
  readyState = FakeSocket.CONNECTING;
  onopen: ((ev: Event) => unknown) | null = null;
  onmessage: ((ev: MessageEvent) => unknown) | null = null;
  onclose: ((ev: CloseEvent) => unknown) | null = null;
  onerror: ((ev: Event) => unknown) | null = null;

  /** Frames sent by the client: strings for text, `Uint8Array` for binary. */
  readonly sent: (string | Uint8Array)[] = [];
  /** Arguments of `close()` calls. */
  readonly closeCalls: { code?: number; reason?: string }[] = [];

  constructor(readonly url: string) {}

  send(data: string | Uint8Array<ArrayBuffer>): void {
    if (this.readyState !== FakeSocket.OPEN) {
      throw new Error('send on a socket that is not open');
    }
    this.sent.push(typeof data === 'string' ? data : new Uint8Array(data));
  }

  close(code?: number, reason?: string): void {
    this.closeCalls.push({ code, reason });
    this.readyState = FakeSocket.CLOSED;
  }

  /** Text frames sent by the client, parsed as JSON. */
  get controls(): unknown[] {
    return this.sent.filter((f): f is string => typeof f === 'string').map((f) => JSON.parse(f));
  }

  /** Binary frames sent by the client, decoded as UTF-8. */
  get inputs(): string[] {
    const decoder = new TextDecoder();
    return this.sent
      .filter((f): f is Uint8Array => typeof f !== 'string')
      .map((f) => decoder.decode(f));
  }

  open(): void {
    this.readyState = FakeSocket.OPEN;
    this.onopen?.(new Event('open'));
  }

  serverText(message: unknown): void {
    this.onmessage?.(new MessageEvent('message', { data: JSON.stringify(message) }));
  }

  serverBinary(text: string): void {
    const bytes = new TextEncoder().encode(text);
    this.onmessage?.(new MessageEvent('message', { data: bytes.buffer }));
  }

  serverClose(code: number, reason = ''): void {
    this.readyState = FakeSocket.CLOSED;
    this.onclose?.({ code, reason, wasClean: code === 1000 } as CloseEvent);
  }
}

/** A socket factory that remembers every socket it created. */
export function fakeSocketFactory(): {
  factory: (url: string) => FakeSocket;
  sockets: FakeSocket[];
} {
  const sockets: FakeSocket[] = [];
  return {
    sockets,
    factory: (url: string) => {
      const s = new FakeSocket(url);
      sockets.push(s);
      return s;
    },
  };
}

/** A terminal session for tests. */
export function testSession(overrides: Fields<TerminalSession> = {}): TerminalSession {
  return create(TerminalSessionSchema, {
    id: 'sess-1',
    serverId: 'srv-1',
    serverName: 'web-01',
    userId: 'u1',
    username: 'admin',
    loginUser: 'root',
    clientIp: '203.0.113.7',
    startedAt: timestampFromDate(new Date('2026-12-07T12:00:00Z')),
    endedAt: timestampFromDate(new Date('2026-12-07T12:05:30Z')),
    exitCode: 0,
    endReason: 'exit',
    inputBytes: 120n,
    outputBytes: 4096n,
    recordingBytes: 8192n,
    recordingTruncated: false,
    cols: 120,
    rows: 40,
    ...overrides,
  });
}

/** A small asciicast v2 recording. */
export const TEST_CAST = [
  JSON.stringify({
    version: 2,
    width: 80,
    height: 24,
    timestamp: 1796644800,
    env: { TERM: 'xterm-256color' },
  }),
  JSON.stringify([0.5, 'o', 'root@web-01:~# ']),
  JSON.stringify([1.0, 'i', 'ls\r']),
  JSON.stringify([1.1, 'o', 'ls\r\n']),
  JSON.stringify([1.2, 'o', 'file.txt\r\n']),
  JSON.stringify([10.0, 'r', '100x30']),
  JSON.stringify([10.5, 'm', 'session ended: exit']),
  '',
].join('\n');
