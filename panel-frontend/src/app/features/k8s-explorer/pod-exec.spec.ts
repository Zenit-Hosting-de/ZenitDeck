import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog } from 'zenit-ui';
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

interface SetupOptions {
  execTicketImpl?: (...args: Parameters<K8sExplorerApi['execTicket']>) => ReturnType<K8sExplorerApi['execTicket']>;
  realStepUp?: boolean;
  stepUpDialogResult?: unknown;
  containers?: { name: string; kind: 'init' | 'main' | 'ephemeral' }[];
}

async function setup(opts: SetupOptions = {}) {
  const socketFake = fakeSocketFactory();
  const transport = createRouterTransport((router) =>
    router.service(K8sResourceService, {
      createExecTicket: () => ({ ticket: 't1', websocketPath: '/ws/terminal' }),
    }),
  );
  const stepUp = { run: vi.fn(<R>(action: () => Promise<R>) => action()) };
  const dialog = { open: vi.fn(() => ({ closed: of(opts.stepUpDialogResult) })) };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: TERMINAL_SOCKET_FACTORY, useValue: socketFake.factory },
      ...(opts.realStepUp
        ? [{ provide: ZDialog, useValue: dialog }]
        : [{ provide: StepUp, useValue: stepUp }]),
    ],
  });
  const api = TestBed.inject(K8sExplorerApi);
  const execSpy = vi.spyOn(api, 'execTicket');
  if (opts.execTicketImpl) {
    execSpy.mockImplementation(opts.execTicketImpl);
  }
  const fixture = TestBed.createComponent(PodExec);
  fixture.componentRef.setInput('clusterId', 'k1');
  fixture.componentRef.setInput('namespace', 'default');
  fixture.componentRef.setInput('pod', 'web-1');
  fixture.componentRef.setInput('containers', opts.containers ?? [{ name: 'app', kind: 'main' }]);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  return { fixture, el, sockets: socketFake.sockets, stepUp, dialog, execSpy };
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
    const { fixture, el, sockets } = await setup({
      execTicketImpl: (_c, _t, _cols, _rows, s) => {
        signal = s;
        return pending.promise;
      },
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
    const { fixture, sockets } = await setup({
      execTicketImpl: (_c, _t, _cols, _rows, s) => {
        signal = s;
        return pending.promise;
      },
    });

    const connecting = fixture.componentInstance.connect();
    await settle(fixture);
    fixture.destroy();
    expect(signal?.aborted).toBe(true);

    pending.resolve({ ticket: 'late', websocketPath: '/ws/terminal' } as CreateK8sExecTicketResponse);
    await connecting;

    expect(sockets).toEqual([]);
  });

  it('excludes init containers from the container selector', async () => {
    const { el } = await setup({
      containers: [
        { name: 'init', kind: 'init' },
        { name: 'app', kind: 'main' },
        { name: 'debug', kind: 'ephemeral' },
      ],
    });
    const options = [...el.querySelectorAll<HTMLOptionElement>('#k8s-exec-container option')].map(
      (o) => o.value,
    );
    expect(options).toEqual(['app', 'debug']);
  });

  it('disables connect and ignores submit when the command is invalid', async () => {
    const { fixture, el, execSpy, sockets } = await setup();
    const internal = fixture.componentInstance as unknown as {
      command: { set(v: string): void };
    };
    internal.command.set('sh -c "id"');
    await settle(fixture, 2);

    expect(el.textContent).toContain(TEXTE.k8sExplorer.terminal.befehlUngueltig);
    expect(buttonByText(el, TEXTE.k8sExplorer.terminal.verbinden).disabled).toBe(true);

    await fixture.componentInstance.connect();
    expect(execSpy).not.toHaveBeenCalled();
    expect(sockets).toEqual([]);
  });

  it('retries execTicket after StepUp MFA verification', async () => {
    const { fixture, dialog, execSpy, sockets } = await setup({
      realStepUp: true,
      stepUpDialogResult: true,
    });
    execSpy
      .mockRejectedValueOnce(new ConnectError('fresh second factor required', Code.PermissionDenied))
      .mockResolvedValueOnce({
        ticket: 't-mfa',
        websocketPath: '/ws/terminal',
      } as CreateK8sExecTicketResponse);

    await fixture.componentInstance.connect();
    await settle(fixture);

    expect(dialog.open).toHaveBeenCalledTimes(1);
    expect(execSpy).toHaveBeenCalledTimes(2);
    expect(sockets).toHaveLength(1);
    expect(sockets[0].url).toContain('t-mfa');
    fixture.destroy();
  });

  it('suppresses error alert and shows canceled notice when StepUp is canceled', async () => {
    const { fixture, el, dialog, execSpy, sockets } = await setup({
      realStepUp: true,
      stepUpDialogResult: undefined,
    });
    execSpy.mockRejectedValueOnce(
      new ConnectError('fresh second factor required', Code.PermissionDenied),
    );

    await fixture.componentInstance.connect();
    await settle(fixture);

    expect(dialog.open).toHaveBeenCalledTimes(1);
    expect(execSpy).toHaveBeenCalledTimes(1);
    expect(sockets).toEqual([]);
    expect(el.querySelector('[data-testid="k8s-exec-error"]')).toBeNull();
    expect(el.textContent).toContain(TEXTE.k8sExplorer.terminal.abgebrochen);
  });

  it('shows an error alert for invalid websocket path or RPC errors', async () => {
    const badPath = await setup({
      execTicketImpl: async () =>
        ({ ticket: 't1', websocketPath: 'http://evil.example/ws' }) as CreateK8sExecTicketResponse,
    });
    await badPath.fixture.componentInstance.connect();
    await settle(badPath.fixture);
    expect(badPath.el.querySelector('[data-testid="k8s-exec-error"]')?.textContent).toContain(
      'invalid WebSocket path',
    );
    expect(badPath.el.querySelector('[data-testid="k8s-exec-status"]')?.textContent?.trim()).toBe(
      TEXTE.k8sExplorer.terminal.status.fehler,
    );
    expect(badPath.sockets).toEqual([]);
    TestBed.resetTestingModule();

    const rpcErr = await setup({
      execTicketImpl: async () => {
        throw new ConnectError('cluster is readonly', Code.FailedPrecondition);
      },
    });
    await rpcErr.fixture.componentInstance.connect();
    await settle(rpcErr.fixture);
    expect(rpcErr.el.querySelector('[data-testid="k8s-exec-error"]')?.textContent).toContain(
      TEXTE.k8sExplorer.fehler.nurLesen,
    );
    expect(rpcErr.el.querySelector('[data-testid="k8s-exec-error"]')?.textContent).toContain(
      'cluster is readonly',
    );
  });

  it('transitions to open, forwards terminal output, and disconnects cleanly', async () => {
    const { fixture, el, sockets } = await setup();
    await fixture.componentInstance.connect();
    await settle(fixture);

    sockets[0].open();
    sockets[0].serverText({ type: 'ready', session_id: 's1' });
    await settle(fixture, 2);
    expect(el.querySelector('[data-testid="k8s-exec-status"]')?.textContent?.trim()).toBe(
      TEXTE.k8sExplorer.terminal.status.verbunden,
    );
    expect(el.textContent).toContain(TEXTE.k8sExplorer.terminal.aufzeichnung);

    sockets[0].serverBinary('hello pod');
    await new Promise((resolve) => requestAnimationFrame(resolve));
    await settle(fixture, 2);
    expect(el.querySelector('[data-testid="terminal-output"]')?.textContent).toContain('hello pod');

    buttonByText(el, TEXTE.k8sExplorer.terminal.trennen).click();
    await settle(fixture, 2);
    expect(sockets[0].closeCalls).toEqual([{ code: 1000, reason: 'closed by user' }]);
    expect(el.querySelector('[data-testid="k8s-exec-status"]')?.textContent?.trim()).toBe(
      TEXTE.k8sExplorer.terminal.status.beendet,
    );
    expect(buttonByText(el, TEXTE.k8sExplorer.terminal.erneut)).toBeDefined();
  });
});
