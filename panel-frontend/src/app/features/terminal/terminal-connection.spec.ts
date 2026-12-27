import { TerminalConnection, endReasonFor, terminalSocketUrl } from './terminal-connection';
import { FakeSocket, fakeSocketFactory } from './testing';

function setup(options: { pingIntervalMs?: number; maxSize?: number } = {}) {
  const { factory, sockets } = fakeSocketFactory();
  const output: string[] = [];
  const decoder = new TextDecoder();
  let now = 1_000;
  const conn = new TerminalConnection(factory, 'wss://panel.example/ws/terminal?ticket=t1', {
    output: (d) => output.push(decoder.decode(d)),
    now: () => now,
    ...options,
  });
  const socket = sockets[0];
  return { conn, socket, output, setNow: (n: number) => (now = n) };
}

function ready(socket: FakeSocket, id = 'sess-1') {
  socket.open();
  socket.serverText({ type: 'ready', session_id: id });
}

describe('terminalSocketUrl', () => {
  it.each([
    {
      name: 'https -> wss',
      protocol: 'https:',
      path: '/ws/terminal',
      ticket: 'abc',
      want: 'wss://panel.example/ws/terminal?ticket=abc',
    },
    {
      name: 'http -> ws (dev)',
      protocol: 'http:',
      path: '/ws/terminal',
      ticket: 'abc',
      want: 'ws://panel.example/ws/terminal?ticket=abc',
    },
    {
      name: 'ticket is encoded',
      protocol: 'https:',
      path: '/ws/terminal',
      ticket: 'a+b/c=',
      want: 'wss://panel.example/ws/terminal?ticket=a%2Bb%2Fc%3D',
    },
  ])('$name', ({ protocol, path, ticket, want }) => {
    expect(terminalSocketUrl({ protocol, host: 'panel.example' }, path, ticket)).toBe(want);
  });

  it.each([
    { name: 'relative path', path: 'ws/terminal' },
    { name: 'protocol-relative path', path: '//evil.example/ws' },
    { name: 'absolute URL', path: 'wss://evil.example/ws' },
    { name: 'query in path', path: '/ws/terminal?x=1' },
    { name: 'empty', path: '' },
  ])('rejects $name', ({ path }) => {
    expect(() =>
      terminalSocketUrl({ protocol: 'https:', host: 'panel.example' }, path, 't'),
    ).toThrow(/invalid WebSocket path/);
  });

  it('rejects an empty ticket', () => {
    expect(() => terminalSocketUrl({ protocol: 'https:', host: 'p' }, '/ws/terminal', '')).toThrow(
      /empty ticket/,
    );
  });
});

describe('endReasonFor', () => {
  it.each([
    { code: 1000, ready: true, want: 'normal' },
    { code: 4001, ready: false, want: 'openFailed' },
    { code: 4002, ready: true, want: 'idle' },
    { code: 4003, ready: true, want: 'maxDuration' },
    { code: 4004, ready: true, want: 'recordingFailed' },
    { code: 4005, ready: true, want: 'shutdown' },
    { code: 4006, ready: true, want: 'agentError' },
    { code: 4007, ready: true, want: 'protocolError' },
    { code: 4008, ready: true, want: 'sessionEnded' },
    { code: 1008, ready: false, want: 'rejected' },
    { code: 1006, ready: false, want: 'rejected' },
    { code: 1006, ready: true, want: 'lost' },
    { code: 1011, ready: true, want: 'lost' },
  ])('$code (ready $ready) -> $want', ({ code, ready: wasReady, want }) => {
    expect(endReasonFor(code, wasReady)).toBe(want);
  });
});

describe('TerminalConnection', () => {
  it('uses binary frames as array buffers and becomes open on ready', () => {
    const { conn, socket } = setup();
    expect(socket.binaryType).toBe('arraybuffer');
    expect(conn.state()).toBe('connecting');
    socket.open();
    expect(conn.state()).toBe('connecting');
    socket.serverText({ type: 'ready', session_id: 'sess-9' });
    expect(conn.state()).toBe('open');
    expect(conn.sessionId()).toBe('sess-9');
    expect(conn.openedAt()).toBe(1_000);
  });

  it('passes output bytes through, also before ready', () => {
    const { socket, output } = setup();
    socket.open();
    socket.serverBinary('Welcome\r\n');
    socket.serverText({ type: 'ready', session_id: 's' });
    socket.serverBinary('$ ');
    expect(output).toEqual(['Welcome\r\n', '$ ']);
  });

  it('sends input as UTF-8 binary frames only while open', () => {
    const { conn, socket } = setup();
    socket.open();
    conn.sendInput('early');
    expect(socket.sent).toEqual([]);
    socket.serverText({ type: 'ready', session_id: 's' });
    conn.sendInput('ls -lä\r');
    conn.sendInput('');
    expect(socket.inputs).toEqual(['ls -lä\r']);
    expect(socket.sent[0]).toBeInstanceOf(Uint8Array);
  });

  it.each([
    { name: 'valid', cols: 120, rows: 40, sent: true },
    { name: 'zero cols', cols: 0, rows: 40, sent: false },
    { name: 'too many rows', cols: 80, rows: 1001, sent: false },
    { name: 'fraction', cols: 80.5, rows: 24, sent: false },
    { name: 'same as initial', cols: 80, rows: 24, sent: false },
  ])('resize: $name', ({ cols, rows, sent }) => {
    const { conn, socket } = setup();
    conn.setInitialSize(80, 24);
    ready(socket);
    expect(conn.resize(cols, rows)).toBe(sent);
    expect(socket.controls).toEqual(sent ? [{ type: 'resize', cols, rows }] : []);
  });

  it('does not repeat the same size', () => {
    const { conn, socket } = setup();
    ready(socket);
    conn.resize(100, 30);
    conn.resize(100, 30);
    conn.resize(101, 30);
    expect(socket.controls).toEqual([
      { type: 'resize', cols: 100, rows: 30 },
      { type: 'resize', cols: 101, rows: 30 },
    ]);
  });

  it('ends with the exit code of the shell', () => {
    const { conn, socket } = setup();
    ready(socket);
    socket.serverText({ type: 'exit', code: 130 });
    socket.serverClose(1000, 'session ended');
    expect(conn.state()).toBe('ended');
    expect(conn.end()).toEqual({
      reason: 'exit',
      closeCode: 1000,
      exitCode: 130,
      detail: 'session ended',
    });
  });

  it('reports panel errors with their message', () => {
    const { conn, socket } = setup();
    ready(socket);
    socket.serverText({ type: 'error', message: 'connection to the server lost' });
    socket.serverClose(4006, 'connection to the server lost');
    expect(conn.end()).toEqual({
      reason: 'agentError',
      closeCode: 4006,
      exitCode: undefined,
      detail: 'connection to the server lost',
    });
  });

  it('treats a refused handshake as rejected', () => {
    const { conn, socket } = setup();
    socket.serverClose(1006);
    expect(conn.end()?.reason).toBe('rejected');
  });

  it('collects notices and ignores malformed text frames', () => {
    const { conn, socket } = setup();
    ready(socket);
    socket.onmessage?.(new MessageEvent('message', { data: 'not json' }));
    socket.serverText({ type: 'notice', message: 'recording truncated' });
    socket.serverText({ type: 'unknown' });
    expect(conn.notices()).toEqual(['recording truncated']);
    expect(conn.state()).toBe('open');
  });

  it('closes cleanly on request and ignores later events', () => {
    const { conn, socket, output } = setup();
    ready(socket);
    conn.close();
    expect(socket.closeCalls).toEqual([{ code: 1000, reason: 'closed by user' }]);
    expect(conn.end()?.reason).toBe('client');
    socket.serverBinary('late');
    socket.serverClose(4006);
    expect(output).toEqual([]);
    expect(conn.end()?.reason).toBe('client');
    conn.close();
    expect(socket.closeCalls).toHaveLength(1);
  });

  it('sends keepalive pings while open', () => {
    vi.useFakeTimers();
    try {
      const { conn, socket } = setup({ pingIntervalMs: 1000 });
      ready(socket);
      vi.advanceTimersByTime(2500);
      expect(socket.controls).toEqual([{ type: 'ping' }, { type: 'ping' }]);
      conn.close();
      vi.advanceTimersByTime(5000);
      expect(socket.controls).toHaveLength(2);
    } finally {
      vi.useRealTimers();
    }
  });
  it('detaches handlers and does not start pings when closed before open', () => {
    vi.useFakeTimers();
    try {
      const { conn, socket } = setup({ pingIntervalMs: 1000 });
      conn.close();
      expect(conn.state()).toBe('ended');
      expect(conn.end()?.reason).toBe('client');
      expect(socket.onopen).toBeNull();
      expect(socket.onmessage).toBeNull();
      expect(socket.onclose).toBeNull();
      expect(socket.onerror).toBeNull();
      socket.open();
      vi.advanceTimersByTime(3000);
      expect(socket.controls).toEqual([]);
    } finally {
      vi.useRealTimers();
    }
  });
});
