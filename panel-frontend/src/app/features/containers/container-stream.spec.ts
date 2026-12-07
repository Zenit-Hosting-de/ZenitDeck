import { TestBed } from '@angular/core/testing';
import { describe, expect, it } from 'vitest';
import type { SocketLike } from '../terminal/terminal-connection';
import {
  ContainerStream,
  STREAM_CLOSE_CODES,
  capEntries,
  logEntry,
  regularEnd,
  splitLogChunk,
  streamEndMessage,
  type StreamEnd,
} from './container-stream';
import { TEXTE } from '../../i18n/texte';

class FakeSocket implements SocketLike {
  binaryType: BinaryType = 'blob';
  readyState = 0;
  sent: (string | Uint8Array)[] = [];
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
  message(data: unknown): void {
    this.onmessage?.({ data } as MessageEvent);
  }
  serverClose(code: number, reason = ''): void {
    this.readyState = 3;
    this.onclose?.({ code, reason } as CloseEvent);
  }
}

function setup() {
  const socket = new FakeSocket();
  const out: string[] = [];
  const stream = TestBed.runInInjectionContext(
    () =>
      new ContainerStream(
        () => socket,
        'wss://x/ws/containers/exec?ticket=t',
        (d) => out.push(new TextDecoder().decode(d)),
        500,
      ),
  );
  return { socket, out, stream };
}

describe('ContainerStream', () => {
  it('opens, forwards output and input, validates resize', () => {
    const { socket, out, stream } = setup();
    expect(socket.binaryType).toBe('arraybuffer');
    expect(stream.state()).toBe('connecting');
    stream.sendInput('ls\r');
    expect(socket.sent).toEqual([]);
    socket.open();
    expect(stream.state()).toBe('open');
    socket.message(new TextEncoder().encode('hello').buffer);
    expect(out).toEqual(['hello']);
    stream.sendInput('ls\r');
    expect(socket.sent[0]).toBeInstanceOf(Uint8Array);
    expect(stream.resize(80, 24)).toBe(true);
    expect(socket.sent[1]).toBe('{"type":"resize","cols":80,"rows":24}');
    expect(stream.resize(0, 24)).toBe(false);
    expect(stream.resize(501, 24)).toBe(false);
  });

  it('records the exit message and ends on close', () => {
    const { socket, stream } = setup();
    socket.open();
    socket.message('{"type":"exit","code":3,"error":""}');
    socket.serverClose(STREAM_CLOSE_CODES.normal);
    expect(stream.state()).toBe('ended');
    expect(stream.end()).toEqual({ closeCode: 1000, exitCode: 3, detail: '', byClient: false });
  });

  it('closes from the client', () => {
    const { socket, stream } = setup();
    socket.open();
    stream.close();
    expect(socket.closedWith).toBe(1000);
    expect(stream.end()?.byClient).toBe(true);
  });
});

describe('streamEndMessage', () => {
  const E = TEXTE.container.ende;
  const end = (e: Partial<StreamEnd>): StreamEnd => ({
    closeCode: 1000,
    detail: '',
    byClient: false,
    ...e,
  });
  const cases: [string, StreamEnd, string, boolean][] = [
    ['client', end({ byClient: true }), E.normal, true],
    ['normal', end({}), E.normal, true],
    ['exit 0', end({ exitCode: 0 }), E.exit(0), true],
    ['exit 2', end({ exitCode: 2 }), E.exit(2), false],
    ['exit with error', end({ exitCode: 1, detail: 'boom' }), E.fehler('boom'), false],
    ['idle', end({ closeCode: 4002 }), E.leerlauf, false],
    ['open failed', end({ closeCode: 4001 }), E.oeffnenFehler, false],
    ['session', end({ closeCode: 4008 }), E.sitzungBeendet, false],
    ['lost', end({ closeCode: 1006 }), E.verloren, false],
  ];
  for (const [name, e, text, regular] of cases) {
    it(name, () => {
      expect(streamEndMessage(e)).toBe(text);
      expect(regularEnd(e)).toBe(regular);
    });
  }
});

describe('log lines', () => {
  it('splits chunks and keeps the incomplete rest', () => {
    const a = splitLogChunk('', 'one\ntw', 'web', 0);
    expect(a.entries.map((e) => e.message)).toEqual(['one']);
    expect(a.rest).toBe('tw');
    const b = splitLogChunk(a.rest, 'o\nthree\n', 'web', 1);
    expect(b.entries.map((e) => e.message)).toEqual(['two', 'three']);
    expect(b.rest).toBe('');
  });

  const cases: [string, string, number, boolean][] = [
    ['2026-12-07T12:00:00.123456789Z GET / 200', 'GET / 200', 6, true],
    ['2026-12-07T12:00:00+01:00 [error] failed', '[error] failed', 3, true],
    ['WARNING: disk almost full', 'WARNING: disk almost full', 4, false],
    ['\u001b[31mred\u001b[0m text\r', 'red text', 6, false],
  ];
  for (const [line, message, priority, hasTime] of cases) {
    it(JSON.stringify(line), () => {
      const e = logEntry(line, 'web', 7);
      expect(e.message).toBe(message);
      expect(e.priority).toBe(priority);
      expect(e.time !== undefined).toBe(hasTime);
      expect(e.id).toBe('l7');
    });
  }

  it('caps entries', () => {
    const list = [1, 2, 3].map((i) => logEntry(`l${i}`, 'w', i));
    expect(capEntries(list, [logEntry('x', 'w', 4)], 2).map((e) => e.message)).toEqual(['l3', 'x']);
  });
});
