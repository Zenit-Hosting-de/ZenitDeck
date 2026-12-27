import { DOCUMENT, Injectable, InjectionToken, inject } from '@angular/core';
import { StepUp } from '../../shared/step-up/step-up';
import { TerminalApi } from './terminal-api';
import { TerminalConnection, terminalSocketUrl, type SocketFactory } from './terminal-connection';
import { TERMINAL_SETTINGS } from './terminal-settings';

/** Creates the WebSocket of the terminal; tests replace it with a fake. */
export const TERMINAL_SOCKET_FACTORY = new InjectionToken<SocketFactory>(
  'TERMINAL_SOCKET_FACTORY',
  {
    providedIn: 'root',
    factory: () => (url: string) => new WebSocket(url),
  },
);

/** What {@link TerminalClient.open} needs. */
export interface OpenParams {
  readonly serverId: string;
  /** Local account; empty uses the agent default. */
  readonly loginUser: string;
  readonly cols: number;
  readonly rows: number;
  /** PTY output. */
  readonly output: (data: Uint8Array) => void;
  /** Optional signal to cancel the ticket request before opening the socket. */
  readonly signal?: AbortSignal;
}

/**
 * Opens web terminal sessions: asks for a one-time ticket
 * (CreateTerminalTicket, with the fresh second factor prompt of
 * {@link StepUp} when the panel asks for it) and connects the WebSocket.
 *
 * Errors of the ticket call are thrown unchanged (map them with
 * `terminalError`); a cancelled TOTP prompt throws `StepUpCanceledError`.
 */
@Injectable({ providedIn: 'root' })
export class TerminalClient {
  private readonly api = inject(TerminalApi);
  private readonly stepUp = inject(StepUp);
  private readonly settings = inject(TERMINAL_SETTINGS);
  private readonly socketFactory = inject(TERMINAL_SOCKET_FACTORY);
  private readonly location = inject(DOCUMENT).location;

  async open(params: OpenParams): Promise<TerminalConnection> {
    const max = this.settings.maxSize;
    const cols = clamp(params.cols, max) || this.settings.defaultCols;
    const rows = clamp(params.rows, max) || this.settings.defaultRows;
    const ticket = await this.stepUp.run(() => {
      const req = { serverId: params.serverId, loginUser: params.loginUser, cols, rows };
      return params.signal ? this.api.createTicket(req, params.signal) : this.api.createTicket(req);
    });
    if (params.signal?.aborted) {
      throw new DOMException('Aborted', 'AbortError');
    }
    const url = terminalSocketUrl(
      this.location,
      ticket.websocketPath || this.settings.websocketPath,
      ticket.ticket,
    );
    const conn = new TerminalConnection(this.socketFactory, url, {
      output: params.output,
      pingIntervalMs: this.settings.pingIntervalMs,
      maxSize: max,
    });
    conn.setInitialSize(cols, rows);
    return conn;
  }
}

function clamp(n: number, max: number): number {
  if (!Number.isFinite(n) || n < 1) {
    return 0;
  }
  return Math.min(max, Math.floor(n));
}
