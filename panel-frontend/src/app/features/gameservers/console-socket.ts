import { signal } from '@angular/core';
import type { SocketFactory, SocketLike } from '../terminal/terminal-connection';
import { TEXTE } from '../../i18n/texte';

/** `WebSocket.OPEN`, without depending on the global in tests. */
const OPEN = 1;

/** Close codes of panel/internal/gameserversapi/ws.go. */
export const CONSOLE_CLOSE_CODES = {
  normal: 1000,
  openFailed: 4001,
  idleTimeout: 4002,
  maxDuration: 4003,
  agentError: 4006,
  protocolError: 4007,
  sessionEnded: 4008,
} as const;

/** State of the console connection. */
export type ConsoleState = 'connecting' | 'open' | 'ended';

/** How the console ended. */
export interface ConsoleEnd {
  readonly closeCode: number;
  /** German sentence for the end. */
  readonly message: string;
  /** Close reason or error of the `exit` message; empty when there is none. */
  readonly detail: string;
  /** True if the browser closed the console. */
  readonly byClient: boolean;
}

/** German text for a close code. */
export function consoleEndMessage(code: number): string {
  const E = TEXTE.gameserver.konsole.ende;
  switch (code) {
    case CONSOLE_CLOSE_CODES.normal:
      return E.normal;
    case CONSOLE_CLOSE_CODES.idleTimeout:
      return E.leerlauf;
    case CONSOLE_CLOSE_CODES.maxDuration:
      return E.maxDauer;
    case CONSOLE_CLOSE_CODES.agentError:
      return E.agent;
    case CONSOLE_CLOSE_CODES.protocolError:
      return E.protokoll;
    case CONSOLE_CLOSE_CODES.sessionEnded:
      return E.sitzung;
    case CONSOLE_CLOSE_CODES.openFailed:
      return E.oeffnen;
    default:
      return E.verloren;
  }
}

/**
 * The live console over the WebSocket of panel/internal/gameserversapi/ws.go:
 * - output: binary messages (UTF-8 journal lines, command echo, RCON answers),
 *   split into lines here (a partial line waits for its end);
 * - input: one command per text message `{"type":"input","data":"..."}`;
 * - end: `{"type":"exit","code":N,"error":"..."}` followed by a close frame.
 */
export class ConsoleSocket {
  private readonly stateSignal = signal<ConsoleState>('connecting');
  private readonly endSignal = signal<ConsoleEnd | undefined>(undefined);
  private readonly socket: SocketLike;
  private readonly decoder = new TextDecoder();
  private partial = '';
  private exitError = '';
  private closedByClient = false;

  readonly state = this.stateSignal.asReadonly();
  readonly end = this.endSignal.asReadonly();

  constructor(
    factory: SocketFactory,
    url: string,
    private readonly lines: (lines: string[]) => void,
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

  /** Sends one command; false if the console is not open. */
  send(command: string): boolean {
    if (this.stateSignal() !== 'open' || this.socket.readyState !== OPEN) {
      return false;
    }
    this.socket.send(JSON.stringify({ type: 'input', data: command }));
    return true;
  }

  /** Closes the console from the browser. */
  close(): void {
    if (this.stateSignal() === 'ended') {
      return;
    }
    this.closedByClient = true;
    this.socket.close(CONSOLE_CLOSE_CODES.normal);
    this.finish(CONSOLE_CLOSE_CODES.normal, '');
  }

  private onMessage(ev: MessageEvent): void {
    if (typeof ev.data === 'string') {
      try {
        const m = JSON.parse(ev.data) as { type?: unknown; error?: unknown };
        if (m.type === 'exit' && typeof m.error === 'string') {
          this.exitError = m.error;
        }
      } catch {
        // ignore malformed control messages
      }
      return;
    }
    // Realm-independent ArrayBuffer check (jsdom, workers).
    if (Object.prototype.toString.call(ev.data) !== '[object ArrayBuffer]') {
      return;
    }
    const bytes = new Uint8Array(ev.data as ArrayBuffer);
    const text = this.partial + this.decoder.decode(bytes, { stream: true });
    const parts = text.split(/\r?\n/);
    this.partial = parts.pop() ?? '';
    if (parts.length > 0) {
      this.lines(parts);
    }
  }

  private finish(code: number, reason: string): void {
    if (this.stateSignal() === 'ended') {
      return;
    }
    const rest = this.partial + this.decoder.decode();
    this.partial = '';
    if (rest !== '') {
      this.lines([rest]);
    }
    this.stateSignal.set('ended');
    this.endSignal.set({
      closeCode: code,
      message: consoleEndMessage(code),
      detail: this.exitError || reason,
      byClient: this.closedByClient,
    });
  }
}
