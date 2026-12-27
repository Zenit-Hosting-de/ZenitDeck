import { TestBed } from '@angular/core/testing';
import { createRouterTransport } from '@connectrpc/connect';
import {
  K8sResourceService,
  type CreateK8sExecTicketResponse,
} from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUp } from '../../shared/step-up/step-up';
import { buttonByText, settle } from '../clusters/spec-helpers';
import { TERMINAL_SOCKET_FACTORY } from '../terminal/terminal-client';
import { fakeSocketFactory } from '../terminal/testing';
import { K8sExplorerApi } from './k8s-explorer-api';
import { PodExec } from './pod-exec';
import { TEXTE } from '../../i18n/texte';

function deferred<T>() {
  let resolve!: (v: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

async function setup(execTicketImpl?: (...args: Parameters<K8sExplorerApi['execTicket']>) => ReturnType<K8sExplorerApi['execTicket']>) {
  const socketFake = fakeSocketFactory();
  const transport = createRouterTransport((router) =>
    router.service(K8sResourceService, {
      createExecTicket: () => ({ ticket: 't1', websocketPath: '/ws/terminal' }),
    }),
  );
  const stepUp = { run: vi.fn(<R>(action: () => Promise<R>) => action()) };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: TERMINAL_SOCKET_FACTORY, useValue: socketFake.factory },
      { provide: StepUp, useValue: stepUp },
    ],
  });
  const api = TestBed.inject(K8sExplorerApi);
  if (execTicketImpl) {
    vi.spyOn(api, 'execTicket').mockImplementation(execTicketImpl);
  }
  const fixture = TestBed.createComponent(PodExec);
  fixture.componentRef.setInput('clusterId', 'k1');
  fixture.componentRef.setInput('namespace', 'default');
  fixture.componentRef.setInput('pod', 'web-1');
  fixture.componentRef.setInput('containers', [{ name: 'app', kind: 'main' }]);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  return { fixture, el, sockets: socketFake.sockets, stepUp };
}

describe('PodExec', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('allows canceling a hanging WebSocket handshake', async () => {
    const { fixture, el, sockets } = await setup();
    await fixture.componentInstance.connect();
    await settle(fixture);

    expect(sockets).toHaveLength(1);
    const cancelBtn = buttonByText(el, TEXTE.k8sExplorer.abbrechen);
    expect(cancelBtn.disabled).toBe(false);

    cancelBtn.click();
    await settle(fixture);

    expect(sockets[0].closeCalls).toEqual([{ code: 1000, reason: 'closed by user' }]);
    expect(buttonByText(el, TEXTE.k8sExplorer.terminal.erneut)).toBeDefined();
  });

  it('aborts a pending execTicket request on cancel and ignores late resolution', async () => {
    const pending = deferred<CreateK8sExecTicketResponse>();
    let signal: AbortSignal | undefined;
    const { fixture, el, sockets } = await setup((_c, _t, _cols, _rows, s) => {
      signal = s;
      return pending.promise;
    });

    const connecting = fixture.componentInstance.connect();
    await settle(fixture);
    expect(signal?.aborted).toBe(false);

    buttonByText(el, TEXTE.k8sExplorer.abbrechen).click();
    await settle(fixture);
    expect(signal?.aborted).toBe(true);
    expect(buttonByText(el, TEXTE.k8sExplorer.terminal.verbinden)).toBeDefined();

    pending.resolve({ ticket: 'late', websocketPath: '/ws/terminal' } as CreateK8sExecTicketResponse);
    await connecting;
    await settle(fixture);

    expect(sockets).toEqual([]);
  });

  it('closes a connecting socket on destroy', async () => {
    const { fixture, sockets } = await setup();
    await fixture.componentInstance.connect();
    await settle(fixture);

    expect(sockets).toHaveLength(1);
    fixture.destroy();
    expect(sockets[0].closeCalls).toEqual([{ code: 1000, reason: 'closed by user' }]);
  });

  it('aborts a pending execTicket request on destroy without opening a socket', async () => {
    const pending = deferred<CreateK8sExecTicketResponse>();
    let signal: AbortSignal | undefined;
    const { fixture, sockets } = await setup((_c, _t, _cols, _rows, s) => {
      signal = s;
      return pending.promise;
    });

    const connecting = fixture.componentInstance.connect();
    await settle(fixture);
    fixture.destroy();
    expect(signal?.aborted).toBe(true);

    pending.resolve({ ticket: 'late', websocketPath: '/ws/terminal' } as CreateK8sExecTicketResponse);
    await connecting;

    expect(sockets).toEqual([]);
  });
});
