import { DOCUMENT, Injectable, InjectionToken, inject } from '@angular/core';
import { StepUp } from '../../shared/step-up/step-up';
import { terminalSocketUrl, type SocketFactory } from '../terminal/terminal-connection';
import { ContainersApi, type ExecTicketParams, type LogTicketParams } from './containers-api';
import { CONTAINERS_SETTINGS } from './containers-settings';
import { ContainerStream } from './container-stream';

/** Creates the WebSocket of container streams; tests replace it with a fake. */
export const CONTAINER_SOCKET_FACTORY = new InjectionToken<SocketFactory>(
  'CONTAINER_SOCKET_FACTORY',
  {
    providedIn: 'root',
    factory: () => (url: string) => new WebSocket(url),
  },
);

/**
 * Opens container log and exec streams: asks for a one-time ticket
 * (CreateContainerStreamTicket; exec through {@link StepUp} because the
 * panel may ask for a fresh second factor), then connects the WebSocket the
 * ticket names (`/ws/containers/logs` or `/ws/containers/exec`).
 *
 * Errors of the ticket call are thrown unchanged (map with
 * `containersError`); a cancelled TOTP prompt throws `StepUpCanceledError`.
 */
@Injectable({ providedIn: 'root' })
export class ContainerStreamClient {
  private readonly api = inject(ContainersApi);
  private readonly stepUp = inject(StepUp);
  private readonly settings = inject(CONTAINERS_SETTINGS);
  private readonly socketFactory = inject(CONTAINER_SOCKET_FACTORY);
  private readonly location = inject(DOCUMENT).location;

  async openLogs(
    serverId: string,
    containerId: string,
    params: LogTicketParams,
    output: (data: Uint8Array) => void,
  ): Promise<ContainerStream> {
    const ticket = await this.api.logTicket(serverId, containerId, params);
    const url = terminalSocketUrl(
      this.location,
      ticket.path || this.settings.streams.logsPath,
      ticket.ticket,
    );
    return new ContainerStream(this.socketFactory, url, output);
  }

  async openExec(
    serverId: string,
    containerId: string,
    params: ExecTicketParams,
    output: (data: Uint8Array) => void,
    maxSize: number,
    signal?: AbortSignal,
  ): Promise<ContainerStream> {
    const ticket = await this.stepUp.run(() =>
      this.api.execTicket(serverId, containerId, params, signal),
    );
    if (signal?.aborted) {
      throw new DOMException('aborted', 'AbortError');
    }
    const url = terminalSocketUrl(
      this.location,
      ticket.path || this.settings.streams.execPath,
      ticket.ticket,
    );
    return new ContainerStream(this.socketFactory, url, output, maxSize);
  }
}
