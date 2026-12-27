import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog } from 'zenit-ui';
import {
  ComposeDeploymentSchema,
  ComposeService,
  type ComposeDeployment,
  type DeployComposeStackRequest,
  type ListComposeDeploymentsRequest,
} from '../../../gen/zenitdeck/api/v1/containers_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { TEXTE } from '../../i18n/texte';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { buttonByText, settle } from '../clusters/spec-helpers';
import { COMPOSE_SETTINGS, DEFAULT_COMPOSE_SETTINGS } from './compose-settings';
import { DeployDialog, type DeployDialogData } from './deploy-dialog';

const L = TEXTE.compose.ausrollen;
const TD = TEXTE.compose.deployments;
const TE = TEXTE.compose.editor;

function dep(overrides: Partial<Omit<ComposeDeployment, '$typeName'>> = {}): ComposeDeployment {
  return create(ComposeDeploymentSchema, {
    id: 'd1',
    stackId: 'st-1',
    stackName: 'web',
    serverId: 'srv-1',
    state: 'pending',
    jobId: 'job-1',
    ...overrides,
  });
}

function checkboxByLabel(root: HTMLElement, text: string): HTMLInputElement {
  const match = [...root.querySelectorAll('z-checkbox')].find((el) =>
    el.textContent?.replace(/\s+/g, ' ').trim().includes(text),
  );
  const input = match?.querySelector<HTMLInputElement>('input[type="checkbox"]');
  if (!input) {
    throw new Error(`no checkbox "${text}"`);
  }
  return input;
}

interface SetupOptions {
  data?: Partial<DeployDialogData>;
  stepUpResult?: boolean | undefined;
  deployPollMs?: number;
  deployPollTimeoutMs?: number;
  deployHandler?: (req: DeployComposeStackRequest) => {
    jobIds: string[];
    deployments: ComposeDeployment[];
  };
  listDeploymentsHandler?: (
    req: ListComposeDeploymentsRequest,
  ) => ComposeDeployment[] | Promise<ComposeDeployment[]>;
  wait?: boolean;
}

async function setup(options: SetupOptions = {}) {
  const deployCalls: DeployComposeStackRequest[] = [];
  const listCalls: ListComposeDeploymentsRequest[] = [];
  const closed: (boolean | undefined)[] = [];
  const dialog = {
    open: vi.fn((component: unknown) =>
      component === StepUpDialog ? { closed: of(options.stepUpResult) } : { closed: of(undefined) },
    ),
  };
  const data: DeployDialogData = {
    stackId: 'st-1',
    name: 'web',
    privileged: false,
    targetServerIds: ['srv-1'],
    servers: [
      { id: 'srv-1', name: 'web-01' },
      { id: 'srv-2', name: 'web-02' },
    ],
    ...options.data,
  };
  const transport = createRouterTransport((router) =>
    router.service(ComposeService, {
      deployStack: (req) => {
        deployCalls.push(req);
        if (options.deployHandler) {
          return options.deployHandler(req);
        }
        return {
          jobIds: ['job-1'],
          deployments: [dep({ serverId: req.serverIds[0] ?? 'srv-1', state: 'deploying', jobId: 'job-1' })],
        };
      },
      listDeployments: async (req) => {
        listCalls.push(req);
        const deployments = options.listDeploymentsHandler
          ? await options.listDeploymentsHandler(req)
          : [];
        return { deployments };
      },
    }),
  );

  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DIALOG_DATA, useValue: data },
      { provide: DialogRef, useValue: { close: (v?: boolean) => closed.push(v) } },
      { provide: ZDialog, useValue: dialog },
      {
        provide: COMPOSE_SETTINGS,
        useValue: {
          ...DEFAULT_COMPOSE_SETTINGS,
          deployPollMs: options.deployPollMs ?? 1000,
          deployPollTimeoutMs: options.deployPollTimeoutMs ?? 5000,
        },
      },
    ],
  });
  const fixture = TestBed.createComponent(DeployDialog);
  if (options.wait === false) {
    fixture.detectChanges();
  } else {
    await settle(fixture, 2);
  }
  const el = fixture.nativeElement as HTMLElement;
  return { fixture, el, dialog, deployCalls, listCalls, closed };
}

async function flushFake(fixture: { detectChanges: () => void }, ticks = 4): Promise<void> {
  for (let i = 0; i < ticks; i++) {
    await Promise.resolve();
    fixture.detectChanges();
  }
}

describe('DeployDialog', () => {
  afterEach(() => {
    vi.useRealTimers();
    TestBed.resetTestingModule();
  });

  it('preselects only known targets, supports toggling/selectAll, and closes false on cancel', async () => {
    const { fixture, el, deployCalls, closed } = await setup({
      data: { targetServerIds: ['srv-2', 'unknown-id'] },
    });

    const srv1 = checkboxByLabel(el, 'web-01');
    const srv2 = checkboxByLabel(el, 'web-02');
    expect(srv1.checked).toBe(false);
    expect(srv2.checked).toBe(true);

    buttonByText(el, L.keine).click();
    fixture.detectChanges();
    expect(el.textContent).toContain(L.keineAuswahl);
    expect(buttonByText(el, L.starten).disabled).toBe(true);

    buttonByText(el, L.alle).click();
    fixture.detectChanges();
    expect(srv1.checked).toBe(true);
    expect(srv2.checked).toBe(true);

    srv1.click();
    fixture.detectChanges();
    expect(srv1.checked).toBe(false);

    buttonByText(el, L.abbrechen).click();
    expect(closed).toEqual([false]);
    expect(deployCalls).toEqual([]);
  });

  it('shows empty servers message and keeps deploy disabled', async () => {
    const { el } = await setup({ data: { servers: [], targetServerIds: [] } });
    expect(el.textContent).toContain(L.keineServer);
    expect(buttonByText(el, L.starten).disabled).toBe(true);
  });

  it('requires explicit allowPrivileged confirmation for privileged stacks and forwards pull', async () => {
    const { fixture, el, deployCalls } = await setup({
      data: {
        privileged: true,
        targetServerIds: ['srv-2', 'srv-1'],
      },
      deployHandler: () => ({
        jobIds: ['j1', 'j2'],
        deployments: [
          dep({ id: 'd1', serverId: 'srv-1', state: 'deployed', jobId: 'j1' }),
          dep({ id: 'd2', serverId: 'srv-2', state: 'deployed', jobId: 'j2' }),
        ],
      }),
    });

    expect(el.textContent).toContain(L.privilegiertHinweis);
    expect(buttonByText(el, L.starten).disabled).toBe(true);

    checkboxByLabel(el, L.pull).click();
    checkboxByLabel(el, L.privilegiert).click();
    fixture.detectChanges();
    expect(buttonByText(el, L.starten).disabled).toBe(false);

    buttonByText(el, L.starten).click();
    await settle(fixture, 4);

    // Preserves order of data.servers rather than targetServerIds.
    expect(deployCalls).toHaveLength(1);
    expect(deployCalls[0]).toMatchObject({
      id: 'st-1',
      serverIds: ['srv-1', 'srv-2'],
      pull: true,
      allowPrivileged: true,
    });
    expect(el.querySelector('[data-testid="deploy-progress"]')?.textContent).toContain(
      L.fertig(2, 2),
    );
  });

  it('retries deployStack after successful StepUp verification', async () => {
    let attempts = 0;
    const { fixture, el, dialog, deployCalls } = await setup({
      stepUpResult: true,
      deployHandler: () => {
        attempts++;
        if (attempts === 1) {
          throw new ConnectError('fresh second factor required: deploy', Code.PermissionDenied);
        }
        return {
          jobIds: ['j1'],
          deployments: [dep({ serverId: 'srv-1', state: 'deployed', jobId: 'j1' })],
        };
      },
    });

    buttonByText(el, L.starten).click();
    await settle(fixture, 4);

    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(deployCalls).toHaveLength(2);
    expect(el.textContent).not.toContain(L.fehler);
    expect(el.textContent).not.toContain(TE.abgebrochen);
    expect(el.querySelector('[data-testid="deploy-progress"]')?.textContent).toContain(
      L.fertig(1, 1),
    );
  });

  it('suppresses error alert and shows canceled notice when StepUp is canceled', async () => {
    const { fixture, el, dialog, deployCalls, closed } = await setup({
      stepUpResult: undefined,
      deployHandler: () => {
        throw new ConnectError('fresh second factor required: deploy', Code.PermissionDenied);
      },
    });

    buttonByText(el, L.starten).click();
    await settle(fixture, 4);

    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(deployCalls).toHaveLength(1);
    expect(el.textContent).toContain(TE.abgebrochen);
    expect(el.textContent).not.toContain(L.fehler);
    expect(closed).toEqual([]);
    expect(buttonByText(el, L.starten).disabled).toBe(false);
  });

  it('shows mapped error message and detail when deployStack fails', async () => {
    const { fixture, el, deployCalls } = await setup({
      deployHandler: () => {
        throw new ConnectError('agent down', Code.Unavailable);
      },
    });

    buttonByText(el, L.starten).click();
    await settle(fixture, 4);

    expect(deployCalls).toHaveLength(1);
    expect(el.textContent).toContain(L.fehler);
    expect(el.textContent).toContain(TEXTE.container.fehler.offline);
    expect(el.textContent).toContain('agent down');
    expect(buttonByText(el, L.starten).disabled).toBe(false);
  });

  it('polls progress ignoring old jobs and transient errors, then stops when finished', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
    let pollCount = 0;
    const { fixture, el, listCalls, closed } = await setup({
      wait: false,
      deployPollMs: 1000,
      deployPollTimeoutMs: 10_000,
      data: { targetServerIds: ['srv-1', 'srv-2'] },
      deployHandler: () => ({
        jobIds: ['j1', 'j2'],
        deployments: [dep({ serverId: 'srv-1', state: 'deploying', jobId: 'j1' })],
      }),
      listDeploymentsHandler: () => {
        pollCount++;
        if (pollCount === 1) {
          throw new Error('transient');
        }
        if (pollCount === 2) {
          return [
            dep({ serverId: 'srv-1', state: 'deployed', jobId: 'j1' }),
            dep({ serverId: 'srv-2', state: 'deployed', jobId: 'old-job' }),
          ];
        }
        return [
          dep({ serverId: 'srv-1', state: 'deployed', jobId: 'j1' }),
          dep({ serverId: 'srv-2', state: 'failed', jobId: 'j2', error: 'pull failed' }),
        ];
      },
    });

    buttonByText(el, L.starten).click();
    for (let i = 0; i < 10 && !el.querySelector('[data-testid="deploy-progress"]'); i++) {
      await vi.advanceTimersByTimeAsync(0);
      await flushFake(fixture, 4);
    }

    // srv-2 has no deployment yet so renders pending badge.
    expect(el.textContent).toContain(TD.zustaende['pending']);
    expect(el.querySelector('[data-testid="deploy-progress"]')?.textContent).toContain(
      L.laeuft(0, 2),
    );

    await vi.advanceTimersByTimeAsync(1000);
    await flushFake(fixture, 6);
    expect(listCalls).toHaveLength(1);
    expect(listCalls[0].stackId).toBe('st-1');
    expect(el.querySelector('[data-testid="deploy-progress"]')?.textContent).toContain(
      L.laeuft(0, 2),
    );

    await vi.advanceTimersByTimeAsync(1000);
    await flushFake(fixture, 6);
    expect(listCalls).toHaveLength(2);
    expect(el.querySelector('[data-testid="deploy-progress"]')?.textContent).toContain(
      L.laeuft(1, 2),
    );

    await vi.advanceTimersByTimeAsync(1000);
    await flushFake(fixture, 6);
    expect(listCalls).toHaveLength(3);
    expect(el.querySelector('[data-testid="deploy-progress"]')?.textContent).toContain(
      L.fertig(1, 2),
    );
    expect(el.textContent).toContain('pull failed');

    // No further polling after terminal completion.
    await vi.advanceTimersByTimeAsync(5000);
    await flushFake(fixture, 4);
    expect(listCalls).toHaveLength(3);

    buttonByText(el, L.schliessen).click();
    expect(closed).toEqual([true]);
  });

  it('shows timeout notice and stops polling after deployPollTimeoutMs', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
    const { fixture, el, listCalls } = await setup({
      wait: false,
      deployPollMs: 1000,
      deployPollTimeoutMs: 1500,
      deployHandler: () => ({
        jobIds: ['j1'],
        deployments: [dep({ serverId: 'srv-1', state: 'deploying', jobId: 'j1' })],
      }),
      listDeploymentsHandler: () => [dep({ serverId: 'srv-1', state: 'deploying', jobId: 'j1' })],
    });

    buttonByText(el, L.starten).click();
    await flushFake(fixture, 6);

    await vi.advanceTimersByTimeAsync(1000);
    await flushFake(fixture, 6);
    expect(listCalls).toHaveLength(1);
    expect(el.textContent).not.toContain(L.zeitueberschritten);

    await vi.advanceTimersByTimeAsync(1000);
    await flushFake(fixture, 6);
    expect(listCalls).toHaveLength(2);
    expect(el.textContent).toContain(L.zeitueberschritten);

    await vi.advanceTimersByTimeAsync(5000);
    await flushFake(fixture, 4);
    expect(listCalls).toHaveLength(2);
  });

  it('stops polling when destroyed', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
    const { fixture, el, listCalls } = await setup({
      wait: false,
      deployPollMs: 1000,
      deployPollTimeoutMs: 10_000,
    });

    buttonByText(el, L.starten).click();
    await flushFake(fixture, 6);
    fixture.destroy();

    await vi.advanceTimersByTimeAsync(5000);
    expect(listCalls).toHaveLength(0);
  });
});
