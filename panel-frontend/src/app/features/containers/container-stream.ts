import { signal } from '@angular/core';
import type { LogViewerEntry } from '../../placeholders/log-viewer/log-viewer';
import type { SocketFactory, SocketLike } from '../terminal/terminal-connection';
import { TEXTE } from '../../i18n/texte';

/** `WebSocket.OPEN`, without depending on the global in tests. */
const OPEN = 1;

/** Close codes of panel/internal/containersapi/ws.go (same as the web terminal). */
export const STREAM_CLOSE_CODES = {
  normal: 1000,
  abnormal: 1006,
  policyViolation: 1008,
  openFailed: 4001,
  idleTimeout: 4002,
  maxDuration: 4003,
  agentError: 4006,
  protocolError: 4007,
  sessionEnded: 4008,
} as const;

/** State of a container stream. */
export type StreamState = 'connecting' | 'open' | 'ended';

/** How a stream ended. */
export interface StreamEnd {
  readonly closeCode: number;
  /** Exit code from the `exit` message (exec), if any. */
  readonly exitCode?: number;
  /** Error text of the `exit` message or the close reason; empty when there is none. */
  readonly detail: string;
  /** True if the browser closed the stream. */
  readonly byClient: boolean;
}

/**
 * One container log or exec stream over the WebSocket of
 * panel/internal/containersapi/ws.go:
 * - output: binary messages (raw bytes);
 * - exec input: binary messages; resize: `{"type":"resize","cols":N,"rows":N}`;
 * - end: `{"type":"exit","code":N,"error":"..."}` followed by a close frame.
 *
 * Unlike the web terminal there is no `ready` message: the stream counts as
 * open as soon as the socket is open. No keepalive pings are sent (the panel
 * would end the stream with a protocol error).
 */
export class ContainerStream {
  private readonly stateSignal = signal<StreamState>('connecting');
  private readonly endSignal = signal<StreamEnd | undefined>(undefined);
  private readonly socket: SocketLike;
  private exitCode: number | undefined;
  private exitError = '';
  private closedByClient = false;

  readonly state = this.stateSignal.asReadonly();
  readonly end = this.endSignal.asReadonly();

  constructor(
    factory: SocketFactory,
    url: string,
    private readonly output: (data: Uint8Array) => void,
    private readonly maxSize = 1000,
  ) {
    this.socket = factory(url);
    this.socket.binaryType = 'arraybuffer';
    this.socket.onopen = () => {
      if (this.stateSignal() === 'connecting') {
        this.stateSignal.set('open');
      }
    };
    this.socket.onmessage = (ev) => this.onMessage(ev);
    this.socket.onclose = (ev) => this.finish(ev.code, ev.reason);
    this.socket.onerror = () => undefined;
  }

  /** Sends input bytes (exec only); ignored unless open. */
  sendInput(data: string | Uint8Array): void {
    if (!this.isOpen()) {
      return;
    }
    const bytes = typeof data === 'string' ? new TextEncoder().encode(data) : data;
    this.socket.send(new Uint8Array(bytes) as Uint8Array<ArrayBuffer>);
  }

  /** Sends a resize; invalid sizes are ignored (the panel would end the stream). */
  resize(cols: number, rows: number): boolean {
    if (!this.isOpen() || !validSize(cols, this.maxSize) || !validSize(rows, this.maxSize)) {
      return false;
    }
    this.socket.send(JSON.stringify({ type: 'resize', cols, rows }));
    return true;
  }

  /** Closes the stream from the browser side. */
  close(): void {
    if (this.stateSignal() === 'ended') {
      return;
    }
    this.closedByClient = true;
    this.socket.close(STREAM_CLOSE_CODES.normal);
    this.finish(STREAM_CLOSE_CODES.normal, '');
  }

  private isOpen(): boolean {
    return this.stateSignal() === 'open' && this.socket.readyState === OPEN;
  }

  private onMessage(ev: MessageEvent): void {
    const data: unknown = ev.data;
    if (typeof data === 'string') {
      try {
        const msg = JSON.parse(data) as { type?: unknown; code?: unknown; error?: unknown };
        if (msg.type === 'exit') {
          this.exitCode = typeof msg.code === 'number' ? msg.code : undefined;
          this.exitError = typeof msg.error === 'string' ? msg.error : '';
        }
      } catch {
        // Unknown text frames are ignored.
      }
      return;
    }
    // Tag check instead of instanceof: the buffer may come from another realm.
    if (Object.prototype.toString.call(data) === '[object ArrayBuffer]') {
      this.output(new Uint8Array(data as ArrayBuffer));
    } else if (ArrayBuffer.isView(data)) {
      this.output(new Uint8Array(data.buffer, data.byteOffset, data.byteLength));
    }
  }

  private finish(code: number, reason: string): void {
    if (this.endSignal()) {
      return;
    }
    this.stateSignal.set('ended');
    this.endSignal.set({
      closeCode: code,
      exitCode: this.exitCode,
      detail: this.exitError || reason || '',
      byClient: this.closedByClient,
    });
  }
}

function validSize(n: number, max: number): boolean {
  return Number.isInteger(n) && n >= 1 && n <= max;
}

/** German sentence for the end of a stream. */
export function streamEndMessage(end: StreamEnd): string {
  const E = TEXTE.container.ende;
  if (end.byClient) {
    return E.normal;
  }
  if (end.exitCode !== undefined && end.exitCode !== 0) {
    return end.detail ? E.fehler(end.detail) : E.exit(end.exitCode);
  }
  switch (end.closeCode) {
    case STREAM_CLOSE_CODES.normal:
      return end.exitCode !== undefined ? E.exit(end.exitCode) : E.normal;
    case STREAM_CLOSE_CODES.idleTimeout:
      return E.leerlauf;
    case STREAM_CLOSE_CODES.maxDuration:
      return E.maxDauer;
    case STREAM_CLOSE_CODES.openFailed:
      return E.oeffnenFehler;
    case STREAM_CLOSE_CODES.agentError:
      return E.agentFehler;
    case STREAM_CLOSE_CODES.protocolError:
      return E.protokoll;
    case STREAM_CLOSE_CODES.sessionEnded:
      return E.sitzungBeendet;
    case STREAM_CLOSE_CODES.policyViolation:
      return E.abgelehnt;
    default:
      return E.verloren;
  }
}

/** True for regular ends (alert `info` instead of `warning`). */
export function regularEnd(end: StreamEnd): boolean {
  return end.byClient || (end.closeCode === STREAM_CLOSE_CODES.normal && !end.exitCode);
}

// ---------------------------------------------------------------- log lines

/** RFC 3339 timestamp the runtime prepends with `--timestamps`. */
const TS_RE = /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2}))\s/;
const ERROR_RE = /\b(error|err|fatal|panic|crit(ical)?|exception)\b/i;
const WARN_RE = /\b(warn(ing)?)\b/i;
// eslint-disable-next-line no-control-regex
const ANSI_RE = /\x1b\[[0-9;?]*[A-Za-z]/g;

/** Turns one log line into a viewer entry: timestamp split off, a priority guessed from the text. */
export function logEntry(line: string, source: string, id: number): LogViewerEntry {
  let text = line.replace(ANSI_RE, '').replace(/\r$/, '');
  let time: Date | undefined;
  const m = TS_RE.exec(text);
  if (m) {
    const d = new Date(m[1]);
    if (!Number.isNaN(d.getTime())) {
      time = d;
      text = text.slice(m[0].length);
    }
  }
  const priority = ERROR_RE.test(text) ? 3 : WARN_RE.test(text) ? 4 : 6;
  return { id: `l${id}`, time, priority, unit: source, message: text };
}

/** Result of {@link splitLogChunk}. */
export interface SplitResult {
  readonly entries: LogViewerEntry[];
  /** Incomplete last line, to be prepended to the next chunk. */
  readonly rest: string;
}

/** Splits decoded text (plus the rest of the previous chunk) into complete lines. */
export function splitLogChunk(
  rest: string,
  chunk: string,
  source: string,
  firstId: number,
): SplitResult {
  const parts = (rest + chunk).split('\n');
  const tail = parts.pop() ?? '';
  return { entries: parts.map((line, i) => logEntry(line, source, firstId + i)), rest: tail };
}

/** Appends entries and keeps at most `max` (newest). */
export function capEntries(
  list: readonly LogViewerEntry[],
  add: readonly LogViewerEntry[],
  max: number,
): LogViewerEntry[] {
  const out = [...list, ...add];
  return out.length > max ? out.slice(out.length - max) : out;
}
