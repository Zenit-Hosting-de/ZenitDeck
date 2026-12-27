import { Injectable, inject } from '@angular/core';
import { createClient } from '@connectrpc/connect';
import {
  TerminalService,
  type CreateTerminalTicketResponse,
  type TerminalSession,
} from '../../../gen/zenitdeck/api/v1/terminal_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';

/** Parameters of {@link TerminalApi.createTicket}. */
export interface TicketParams {
  readonly serverId: string;
  readonly cols: number;
  readonly rows: number;
  /** Local account; empty uses the agent default. */
  readonly loginUser: string;
}

/** Filter of {@link TerminalApi.listSessions}. */
export interface SessionFilter {
  readonly serverId?: string;
  readonly userId?: string;
  readonly pageSize?: number;
  readonly pageToken?: string;
}

/** Thrown by {@link TerminalApi.getRecording} when the recording exceeds the byte limit. */
export class RecordingTooLargeError extends Error {
  constructor(readonly limit: number) {
    super(`recording larger than ${limit} bytes`);
    this.name = 'RecordingTooLargeError';
  }
}

/** Typed access to `zenitdeck.api.v1.TerminalService`. */
@Injectable({ providedIn: 'root' })
export class TerminalApi {
  private readonly client = createClient(TerminalService, inject(CONNECT_TRANSPORT));

  /**
   * Asks for a one-time WebSocket ticket. Fails with `PermissionDenied`
   * "fresh second factor required" when the second factor is too old.
   */
  createTicket(params: TicketParams, signal?: AbortSignal): Promise<CreateTerminalTicketResponse> {
    return this.client.createTerminalTicket(
      {
        serverId: params.serverId,
        cols: params.cols,
        rows: params.rows,
        loginUser: params.loginUser,
      },
      signal ? { signal } : undefined,
    );
  }

  /** Terminal sessions, newest first. */
  async listSessions(
    filter: SessionFilter = {},
    signal?: AbortSignal,
  ): Promise<{ sessions: TerminalSession[]; nextPageToken: string }> {
    const res = await this.client.listSessions(
      {
        serverId: filter.serverId ?? '',
        userId: filter.userId ?? '',
        pageSize: filter.pageSize ?? 0,
        pageToken: filter.pageToken ?? '',
      },
      { signal },
    );
    return { sessions: res.sessions, nextPageToken: res.nextPageToken };
  }

  /**
   * Loads the whole asciicast v2 recording of a session (the concatenated
   * chunks of the GetRecording stream). Stops with
   * {@link RecordingTooLargeError} beyond `maxBytes`.
   */
  async getRecording(
    sessionId: string,
    maxBytes: number,
    signal?: AbortSignal,
  ): Promise<Uint8Array<ArrayBuffer>> {
    const parts: Uint8Array[] = [];
    let total = 0;
    for await (const chunk of this.client.getRecording({ sessionId }, { signal })) {
      total += chunk.data.length;
      if (total > maxBytes) {
        throw new RecordingTooLargeError(maxBytes);
      }
      parts.push(chunk.data);
    }
    const out = new Uint8Array(total);
    let offset = 0;
    for (const part of parts) {
      out.set(part, offset);
      offset += part.length;
    }
    return out;
  }
}
