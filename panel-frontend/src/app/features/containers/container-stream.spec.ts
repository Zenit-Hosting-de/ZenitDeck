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

  it('handles Uint8Array slices, ignores invalid frames, and keeps close/finish idempotent', () => {
    const { socket, out, stream } = setup();
    socket.open();
    const backing = new TextEncoder().encode('xxokyy');
    socket.message(backing.subarray(2, 4));
    expect(out).toEqual(['ok']);

    stream.sendInput(new Uint8Array([65, 66]));
    expect(socket.sent[0]).toEqual(new Uint8Array([65, 66]));

    socket.message('{not-json');
    socket.message('{"type":"other","code":9}');
    socket.message('{"type":"exit","code":"bad","error":123}');
    socket.onerror?.(new Event('error'));
    expect(stream.resize(1.5, 24)).toBe(false);
    expect(stream.resize(80, -1)).toBe(false);

    stream.close();
    stream.close();
    socket.open();
    socket.serverClose(STREAM_CLOSE_CODES.abnormal, 'late');
    stream.sendInput('ignored');
    expect(stream.resize(80, 24)).toBe(false);
    expect(stream.state()).toBe('ended');
    expect(stream.end()).toEqual({ closeCode: 1000, exitCode: undefined, detail: '', byClient: true });
    expect(socket.sent).toHaveLength(1);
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
    ['max duration', end({ closeCode: 4003 }), E.maxDauer, false],
    ['open failed', end({ closeCode: 4001 }), E.oeffnenFehler, false],
    ['agent error', end({ closeCode: 4006 }), E.agentFehler, false],
    ['protocol error', end({ closeCode: 4007 }), E.protokoll, false],
    ['session', end({ closeCode: 4008 }), E.sitzungBeendet, false],
    ['policy violation', end({ closeCode: 1008 }), E.abgelehnt, false],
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
    ['2026-99-99T99:99:99Z bad date', '2026-99-99T99:99:99Z bad date', 6, false],
    ['panic: something broke', 'panic: something broke', 3, false],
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

  it('caps entries and leaves shorter lists intact', () => {
    const list = [1, 2, 3].map((i) => logEntry(`l${i}`, 'w', i));
    expect(capEntries(list, [logEntry('x', 'w', 4)], 2).map((e) => e.message)).toEqual(['l3', 'x']);
    expect(capEntries(list, [logEntry('x', 'w', 4)], 10)).toHaveLength(4);
  });
});
