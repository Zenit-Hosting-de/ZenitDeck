import { describe, expect, it, vi } from 'vitest';
import type { SocketLike } from '../terminal/terminal-connection';
import { CONSOLE_CLOSE_CODES, ConsoleSocket } from './console-socket';
import { TEXTE } from '../../i18n/texte';

class FakeSocket implements SocketLike {
  binaryType: BinaryType = 'blob';
  readyState = 0;
  sent: unknown[] = [];
  closedWith: number | undefined;
  onopen: ((ev: Event) => unknown) | null = null;
  onmessage: ((ev: MessageEvent) => unknown) | null = null;
  onclose: ((ev: CloseEvent) => unknown) | null = null;
  onerror: ((ev: Event) => unknown) | null = null;
  send(data: string | Uint8Array): void {
    this.sent.push(data);
  }
  close(code?: number): void {
    this.closedWith = code;
  }
  open(): void {
    this.readyState = 1;
    this.onopen?.(new Event('open'));
  }
  bytes(text: string): void {
    this.onmessage?.({ data: new TextEncoder().encode(text).buffer } as MessageEvent);
  }
  text(text: string): void {
    this.onmessage?.({ data: text } as MessageEvent);
  }
  end(code: number, reason = ''): void {
    this.onclose?.({ code, reason } as CloseEvent);
  }
}

function setup() {
  const socket = new FakeSocket();
  const lines: string[] = [];
  const urls: string[] = [];
  const con = new ConsoleSocket(
    (url) => {
      urls.push(url);
      return socket;
    },
    'wss://panel/ws/gameservers/console?ticket=t',
    (l) => lines.push(...l),
  );
  return { socket, lines, urls, con };
}

describe('ConsoleSocket', () => {
  it('splits output into lines and keeps partial lines', () => {
    const { socket, lines, con } = setup();
    expect(socket.binaryType).toBe('arraybuffer');
    socket.open();
    expect(con.state()).toBe('open');
    socket.bytes('[Server] Done\nplayer joi');
    expect(lines).toEqual(['[Server] Done']);
    socket.bytes('ned\r\n');
    expect(lines).toEqual(['[Server] Done', 'player joined']);
    socket.bytes('tail without newline');
    socket.end(CONSOLE_CLOSE_CODES.agentError, 'agent stream ended');
    expect(lines.at(-1)).toBe('tail without newline');
    expect(con.end()).toEqual({
      closeCode: 4006,
      message: TEXTE.gameserver.konsole.ende.agent,
      detail: 'agent stream ended',
      byClient: false,
    });
  });

  it('sends one input message per command, only while open', () => {
    const { socket, con } = setup();
    expect(con.send('list')).toBe(false);
    socket.open();
    expect(con.send('say hi "all"')).toBe(true);
    expect(socket.sent).toEqual([JSON.stringify({ type: 'input', data: 'say hi "all"' })]);
  });

  it('reports the exit error and client close', () => {
    const { socket, con } = setup();
    socket.open();
    socket.text('{"type":"exit","code":1,"error":"unit not found"}');
    socket.end(CONSOLE_CLOSE_CODES.normal);
    expect(con.end()?.detail).toBe('unit not found');

    const second = setup();
    second.socket.open();
    second.con.close();
    expect(second.socket.closedWith).toBe(1000);
    expect(second.con.end()?.byClient).toBe(true);
    const spy = vi.fn();
    second.socket.onclose = spy;
    second.con.close();
    expect(spy).not.toHaveBeenCalled();
  });

  const codes: [number, string][] = [
    [4001, TEXTE.gameserver.konsole.ende.oeffnen],
    [4002, TEXTE.gameserver.konsole.ende.leerlauf],
    [4003, TEXTE.gameserver.konsole.ende.maxDauer],
    [4007, TEXTE.gameserver.konsole.ende.protokoll],
    [4008, TEXTE.gameserver.konsole.ende.sitzung],
    [1006, TEXTE.gameserver.konsole.ende.verloren],
  ];
  for (const [code, message] of codes) {
    it(`close code ${code}`, () => {
      const { socket, con } = setup();
      socket.end(code);
      expect(con.end()?.message).toBe(message);
    });
  }

  it('ignores malformed/non-exit control frames, non-ArrayBuffer payloads, and onerror', () => {
    const { socket, lines, con } = setup();
    socket.open();
    expect(() => {
      socket.text('{invalid json');
      socket.text('{"type":"ping"}');
      socket.text('{"type":"exit","error":123}');
      socket.onmessage?.({ data: { notAnArrayBuffer: true } } as MessageEvent);
      socket.onerror?.(new Event('error'));
    }).not.toThrow();
    expect(lines).toEqual([]);

    socket.end(CONSOLE_CLOSE_CODES.normal, 'done');
    expect(con.end()?.detail).toBe('done');
  });

  it('decodes multi-byte UTF-8 characters split across frames', () => {
    const { socket, lines } = setup();
    socket.open();
    const encoded = new TextEncoder().encode('ÄÖÜ\n');
    socket.onmessage?.({ data: encoded.slice(0, 1).buffer } as MessageEvent);
    socket.onmessage?.({ data: encoded.slice(1).buffer } as MessageEvent);
    expect(lines).toEqual(['ÄÖÜ']);
  });

  it('refuses send when readyState is not OPEN or after ended, and ignores late open/close', () => {
    const { socket, lines, con } = setup();
    socket.open();
    socket.readyState = 2; // CLOSING
    expect(con.send('status')).toBe(false);
    expect(socket.sent).toEqual([]);

    socket.readyState = 1;
    socket.bytes('last');
    socket.end(CONSOLE_CLOSE_CODES.normal, 'bye');
    expect(con.send('status')).toBe(false);
    socket.onopen?.(new Event('open'));
    expect(con.state()).toBe('ended');

    socket.end(CONSOLE_CLOSE_CODES.agentError, 'second close');
    expect(lines).toEqual(['last']);
    expect(con.end()?.closeCode).toBe(CONSOLE_CLOSE_CODES.normal);
  });
});

