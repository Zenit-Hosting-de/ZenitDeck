import { signal } from '@angular/core';

/**
 * The part of the browser `WebSocket` the terminal uses; tests pass a fake.
 * `send` takes text (control messages) or bytes (input).
 */
export interface SocketLike {
  binaryType: BinaryType;
  readonly readyState: number;
  send(data: string | Uint8Array<ArrayBuffer>): void;
  close(code?: number, reason?: string): void;
  onopen: ((ev: Event) => unknown) | null;
  onmessage: ((ev: MessageEvent) => unknown) | null;
  onclose: ((ev: CloseEvent) => unknown) | null;
  onerror: ((ev: Event) => unknown) | null;
}

/** Creates the socket for a URL (normally `url => new WebSocket(url)`). */
export type SocketFactory = (url: string) => SocketLike;

/** `WebSocket.OPEN`, without depending on the global in tests. */
const OPEN = 1;

/** Close codes of the panel (panel/internal/terminal/ws.go) and the standard ones the UI distinguishes. */
export const CLOSE_CODES = {
  normal: 1000,
  abnormal: 1006,
  policyViolation: 1008,
  internalError: 1011,
  openFailed: 4001,
  idleTimeout: 4002,
  maxDuration: 4003,
  recordingFailed: 4004,
  shutdown: 4005,
  agentError: 4006,
  protocolError: 4007,
  sessionEnded: 4008,
} as const;

/**
 * State of a terminal connection:
 * - `connecting`: WebSocket opening or open, the panel has not reported `ready` yet
 * - `open`: the PTY runs (`ready` received)
 * - `ended`: closed; see {@link TerminalEnd}
 */
export type ConnectionState = 'connecting' | 'open' | 'ended';

/** Why a session ended, as far as the UI distinguishes it. */
export type EndReason =
  | 'exit'
  | 'client'
  | 'normal'
  | 'idle'
  | 'maxDuration'
  | 'recordingFailed'
  | 'shutdown'
  | 'agentError'
  | 'protocolError'
  | 'sessionEnded'
  | 'openFailed'
  | 'rejected'
  | 'lost';

/** How a session ended. */
export interface TerminalEnd {
  readonly reason: EndReason;
  /** WebSocket close code. */
  readonly closeCode: number;
  /** Exit code of the shell from the `exit` message, if any. */
  readonly exitCode?: number;
  /** Message of an `error` control message or the close reason; empty when there is none. */
  readonly detail: string;
}

/** Callbacks and options of a {@link TerminalConnection}. */
export interface ConnectionOptions {
  /** PTY output, in order. */
  output(data: Uint8Array): void;
  /** Interval of `{"type":"ping"}` keepalives in milliseconds; 0 disables them. */
  readonly pingIntervalMs?: number;
  /** Upper bound of cols and rows accepted by {@link TerminalConnection.resize}. */
  readonly maxSize?: number;
  /** Current time in milliseconds (tests fake it). */
  readonly now?: () => number;
}

/** A control message of the panel (text frame). */
interface ControlMessage {
  readonly type?: unknown;
  readonly session_id?: unknown;
  readonly code?: unknown;
  readonly message?: unknown;
}

/**
 * Builds the WebSocket URL of the terminal: `wss://<host><path>?ticket=...`
 * (`ws:` only when the page itself is served over plain HTTP, i.e. local
 * development). `path` must be an absolute path on the same origin.
 */
export function terminalSocketUrl(
  location: { protocol: string; host: string },
  path: string,
  ticket: string,
): string {
  if (!/^\/(?!\/)[A-Za-z0-9/_.-]*$/.test(path)) {
    throw new Error(`invalid WebSocket path ${JSON.stringify(path)}`);
  }
  if (!ticket) {
    throw new Error('empty ticket');
  }
  const scheme = location.protocol === 'http:' ? 'ws:' : 'wss:';
  return `${scheme}//${location.host}${path}?ticket=${encodeURIComponent(ticket)}`;
}

/** Maps a close code (plus whether the PTY ever ran) to an {@link EndReason}. */
export function endReasonFor(code: number, wasReady: boolean): EndReason {
  switch (code) {
    case CLOSE_CODES.normal:
      return 'normal';
    case CLOSE_CODES.idleTimeout:
      return 'idle';
    case CLOSE_CODES.maxDuration:
      return 'maxDuration';
    case CLOSE_CODES.recordingFailed:
      return 'recordingFailed';
    case CLOSE_CODES.shutdown:
      return 'shutdown';
    case CLOSE_CODES.agentError:
      return 'agentError';
    case CLOSE_CODES.protocolError:
      return 'protocolError';
    case CLOSE_CODES.sessionEnded:
      return 'sessionEnded';
    case CLOSE_CODES.openFailed:
      return 'openFailed';
    case CLOSE_CODES.policyViolation:
      return 'rejected';
    default:
      // The panel answers a bad ticket, cookie or Origin with an HTTP error,
      // which the browser reports as 1006 before any message arrived.
      return wasReady ? 'lost' : 'rejected';
  }
}

const encoder = new TextEncoder();

/**
 * One WebSocket connection of the web terminal (protocol in
 * proto/zenitdeck/api/v1/terminal.proto): binary frames carry terminal
 * bytes both ways, text frames JSON control messages (`resize`, `ping` from
 * the browser; `ready`, `exit`, `error`, `notice` from the panel).
 *
 * The state lives in signals for the UI. A connection is used once: after
 * `ended` the caller asks for a new ticket and creates a new connection.
 */
export class TerminalConnection {
  private readonly stateSignal = signal<ConnectionState>('connecting');
  private readonly sessionIdSignal = signal('');
  private readonly openedAtSignal = signal<number | undefined>(undefined);
  private readonly endSignal = signal<TerminalEnd | undefined>(undefined);
  private readonly noticesSignal = signal<readonly string[]>([]);

  /** Connection state. */
  readonly state = this.stateSignal.asReadonly();
  /** Session id from the `ready` message; empty before. */
  readonly sessionId = this.sessionIdSignal.asReadonly();
  /** Time (ms) the PTY became ready, for the duration display. */
  readonly openedAt = this.openedAtSignal.asReadonly();
  /** How the session ended; `undefined` while it runs. */
  readonly end = this.endSignal.asReadonly();
  /** `notice` messages of the panel (e.g. "recording truncated"), oldest first. */
  readonly notices = this.noticesSignal.asReadonly();

  private readonly socket: SocketLike;
  private readonly now: () => number;
  private readonly maxSize: number;
  private exitCode: number | undefined;
  private errorDetail = '';
  private closedByClient = false;
  private lastSize: { cols: number; rows: number } | undefined;
  private pingTimer: ReturnType<typeof setInterval> | undefined;

  constructor(
    factory: SocketFactory,
    url: string,
    private readonly options: ConnectionOptions,
  ) {
    this.now = options.now ?? (() => Date.now());
    this.maxSize = options.maxSize ?? 1000;
    this.socket = factory(url);
    this.socket.binaryType = 'arraybuffer';
    this.socket.onmessage = (ev) => this.onMessage(ev);
    this.socket.onclose = (ev) => this.onClose(ev.code, ev.reason);
    this.socket.onerror = () => {
      // The close event follows and carries the details.
    };
    this.socket.onopen = () => this.startPing();
  }

  /** Sends keyboard input (UTF-8) as a binary frame. Ignored unless the PTY runs. */
  sendInput(data: string): void {
    if (data.length === 0 || !this.canSend()) {
      return;
    }
    this.socket.send(encoder.encode(data));
  }

  /**
   * Sends a resize request. Invalid sizes are ignored (the panel would end
   * the session with a protocol error), as are calls before `ready`;
   * repeating the last size sends nothing.
   * Returns whether a message was sent.
   */
  resize(cols: number, rows: number): boolean {
    if (!validSize(cols, this.maxSize) || !validSize(rows, this.maxSize) || !this.canSend()) {
      return false;
    }
    if (this.lastSize?.cols === cols && this.lastSize.rows === rows) {
      return false;
    }
    this.lastSize = { cols, rows };
    this.socket.send(JSON.stringify({ type: 'resize', cols, rows }));
    return true;
  }

  /** Remembers the size the ticket was created with, so an identical first resize is skipped. */
  setInitialSize(cols: number, rows: number): void {
    this.lastSize = { cols, rows };
  }

  /** Closes the connection cleanly (the panel ends the shell and the recording). */
  close(): void {
    if (this.stateSignal() === 'ended') {
      return;
    }
    this.closedByClient = true;
    this.stopPing();
    this.detachHandlers();
    this.socket.close(CLOSE_CODES.normal, 'closed by user');
    // Browsers report the close event asynchronously; the UI is done now.
    this.finish(CLOSE_CODES.normal, '');
  }

  private canSend(): boolean {
    return this.stateSignal() === 'open' && this.socket.readyState === OPEN;
  }

  private onMessage(ev: MessageEvent): void {
    if (this.stateSignal() === 'ended') {
      return;
    }
    const data: unknown = ev.data;
    if (typeof data === 'string') {
      this.onControl(data);
      return;
    }
    if (isArrayBuffer(data)) {
      this.options.output(new Uint8Array(data));
    } else if (ArrayBuffer.isView(data)) {
      this.options.output(new Uint8Array(data.buffer, data.byteOffset, data.byteLength));
    }
  }

  private onControl(text: string): void {
    let msg: ControlMessage;
    try {
      msg = JSON.parse(text) as ControlMessage;
    } catch {
      return; // not ours; the panel only sends JSON
    }
    switch (msg.type) {
      case 'ready':
        this.sessionIdSignal.set(typeof msg.session_id === 'string' ? msg.session_id : '');
        this.openedAtSignal.set(this.now());
        this.stateSignal.set('open');
        return;
      case 'exit':
        this.exitCode = typeof msg.code === 'number' ? msg.code : undefined;
        return;
      case 'error':
        this.errorDetail = typeof msg.message === 'string' ? msg.message : '';
        return;
      case 'notice':
        if (typeof msg.message === 'string') {
          this.noticesSignal.update((n) => [...n, msg.message as string]);
        }
        return;
      default:
        return;
    }
  }

  private onClose(code: number, reason: string): void {
    this.stopPing();
    this.detachHandlers();
    this.finish(code, reason);
  }

  private detachHandlers(): void {
    this.socket.onopen = null;
    this.socket.onmessage = null;
    this.socket.onclose = null;
    this.socket.onerror = null;
  }

  private finish(code: number, reason: string): void {
    if (this.stateSignal() === 'ended') {
      return;
    }
    const wasReady = this.openedAtSignal() !== undefined;
    let endReason: EndReason;
    if (this.closedByClient) {
      endReason = 'client';
    } else if (
      this.exitCode !== undefined &&
      (code === CLOSE_CODES.normal || code === CLOSE_CODES.abnormal)
    ) {
      endReason = 'exit';
    } else {
      endReason = endReasonFor(code, wasReady);
    }
    this.endSignal.set({
      reason: endReason,
      closeCode: code,
      exitCode: this.exitCode,
      detail: this.errorDetail || reason || '',
    });
    this.stateSignal.set('ended');
  }

  private startPing(): void {
    if (this.stateSignal() === 'ended' || this.closedByClient) {
      return;
    }
    const interval = this.options.pingIntervalMs ?? 0;
    if (interval > 0) {
      this.stopPing();
      this.pingTimer = setInterval(() => {
        if (this.canSend()) {
          this.socket.send('{"type":"ping"}');
        }
      }, interval);
    }
  }

  private stopPing(): void {
    clearInterval(this.pingTimer);
    this.pingTimer = undefined;
  }
}

/** `instanceof ArrayBuffer` that also holds across realms (workers, test environments). */
function isArrayBuffer(v: unknown): v is ArrayBuffer {
  return v instanceof ArrayBuffer || Object.prototype.toString.call(v) === '[object ArrayBuffer]';
}

function validSize(n: number, max: number): boolean {
  return Number.isInteger(n) && n >= 1 && n <= max;
}
