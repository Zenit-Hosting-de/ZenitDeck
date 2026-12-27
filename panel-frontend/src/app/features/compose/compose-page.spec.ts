import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  ComposeDeploymentSchema,
  ComposeService,
  ComposeStackSchema,
  type ComposeDeployment,
  type ComposeStack,
  type StopComposeStackRequest,
} from '../../../gen/zenitdeck/api/v1/containers_pb';
import { ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { TEXTE } from '../../i18n/texte';
import { testServer, testUser } from '../../testing/fixtures';
import { buttonByText, settle } from '../clusters/spec-helpers';
import { ComposePage } from './compose-page';
import { COMPOSE_SETTINGS, DEFAULT_COMPOSE_SETTINGS } from './compose-settings';

const S = TEXTE.compose.stacks;
const D = TEXTE.compose.deployments;

function deferred<T>() {
  let resolve!: (v: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function makeStack(overrides: Partial<Omit<ComposeStack, '$typeName'>> = {}): ComposeStack {
  return create(ComposeStackSchema, {
    id: 'st-1',
    name: 'web',
    description: 'Nginx frontend',
    version: 3,
    privileged: false,
    targetServerIds: ['srv-1', 'srv-2'],
    updatedAt: timestampFromDate(new Date('2026-12-07T10:00:00Z')),
    ...overrides,
  });
}

function makeDeployment(overrides: Partial<Omit<ComposeDeployment, '$typeName'>> = {}): ComposeDeployment {
  return create(ComposeDeploymentSchema, {
    id: 'dep-1',
    stackId: 'st-1',
    stackName: 'web',
    serverId: 'srv-1',
    state: 'deployed',
    stackVersion: 3,
    ...overrides,
  });
}

interface SetupOptions {
  role?: Role;
  stacksHandler?: () => ComposeStack[] | Promise<ComposeStack[]>;
  deploymentsHandler?: () => ComposeDeployment[] | Promise<ComposeDeployment[]>;
  serversError?: ConnectError;
  stopError?: ConnectError;
  confirm?: boolean;
  listRefreshMs?: number;
  wait?: boolean;
}

async function setup(options: SetupOptions = {}) {
  let stackCalls = 0;
  let deploymentCalls = 0;
  const stopCalls: StopComposeStackRequest[] = [];
  const dialog = {
    confirm: vi.fn(() => of(options.confirm ?? true)),
    open: vi.fn(() => ({ closed: of(undefined) })),
  };
  const toast = { success: vi.fn(), error: vi.fn() };
  const transport = createRouterTransport((router) => {
    router.service(ComposeService, {
      listStacks: async () => {
        stackCalls++;
        const stacks = options.stacksHandler ? await options.stacksHandler() : [makeStack()];
        return { stacks };
      },
      listDeployments: async () => {
        deploymentCalls++;
        const deployments = options.deploymentsHandler
          ? await options.deploymentsHandler()
          : [makeDeployment()];
        return { deployments };
      },
      stopStack: (req) => {
        stopCalls.push(req);
        if (options.stopError) {
          throw options.stopError;
        }
        return { output: 'stopped' };
      },
    });
    router.service(ServerService, {
      listServers: () => {
        if (options.serversError) {
          throw options.serversError;
        }
        return { servers: [testServer({ id: 'srv-1', name: 'web-01' })] };
      },
    });
  });

  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      {
        provide: COMPOSE_SETTINGS,
        useValue: { ...DEFAULT_COMPOSE_SETTINGS, listRefreshMs: options.listRefreshMs ?? 0 },
      },
    ],
  });
  TestBed.inject(SessionStore).set(testUser(options.role ?? Role.ADMIN));
  const fixture = TestBed.createComponent(ComposePage);
  if (options.wait === false) {
    fixture.detectChanges();
  } else {
    await settle(fixture, 6);
  }
  return {
    fixture,
    el: fixture.nativeElement as HTMLElement,
    dialog,
    toast,
    stopCalls,
    stackCalls: () => stackCalls,
    deploymentCalls: () => deploymentCalls,
  };
}

describe('ComposePage', () => {
  afterEach(() => {
    vi.useRealTimers();
    TestBed.resetTestingModule();
  });

  it('shows stacks sorted by name, privileged badge, and admin actions', async () => {
    const { el } = await setup({
      role: Role.ADMIN,
      stacksHandler: () => [
        makeStack({ id: 's2', name: 'proxy', privileged: true, targetServerIds: ['srv-1'] }),
        makeStack({ id: 's1', name: 'api', version: 1, targetServerIds: ['srv-1', 'srv-2'] }),
      ],
    });

    const createLink = el.querySelector<HTMLAnchorElement>('a[href="/compose/new"]');
    expect(createLink?.textContent).toContain(S.anlegen);

    const rows = [...el.querySelectorAll('tbody tr')];
    expect(rows[0].querySelector('a')?.textContent?.trim()).toBe('api');
    expect(rows[0].textContent).toContain('v1');
    expect(rows[0].textContent).toContain(S.ziele(2));
    expect(rows[1].querySelector('a')?.textContent?.trim()).toBe('proxy');
    expect(rows[1].textContent).toContain(S.privilegiert);
    expect(rows[1].textContent).toContain(S.ziele(1));
    expect(rows[1].querySelector('a')?.getAttribute('href')).toBe('/compose/s2');

    expect(el.querySelector(`button[aria-label="${D.stoppen('web', 'web-01')}"]`)).not.toBeNull();
  });

  for (const [label, role] of [
    ['operator', Role.OPERATOR],
    ['readonly', Role.READONLY],
  ] as const) {
    it(`hides create link and stop buttons for ${label}`, async () => {
      const { el } = await setup({ role });
      expect(el.querySelector('a[href="/compose/new"]')).toBeNull();
      expect(el.querySelector(`button[aria-label="${D.stoppen('web', 'web-01')}"]`)).toBeNull();
    });
  }

  it('shows loading skeleton while stacks load, then empty state when none exist', async () => {
    const pending = deferred<ComposeStack[]>();
    const { fixture, el } = await setup({
      wait: false,
      stacksHandler: () => pending.promise,
      deploymentsHandler: () => [],
    });
    expect(el.querySelector('z-skeleton')).not.toBeNull();

    pending.resolve([]);
    await settle(fixture, 6);
    expect(el.querySelector('z-skeleton')).toBeNull();
    expect(el.textContent).toContain(S.leerTitel);
    expect(el.textContent).toContain(S.leerText);
    expect(el.textContent).toContain(D.leer);
  });

  it('shows load errors for stacks and deployments and retries stacks on button click', async () => {
    let failStacks = true;
    const { fixture, el, stackCalls } = await setup({
      stacksHandler: () => {
        if (failStacks) {
          throw new ConnectError('db down', Code.Unavailable);
        }
        return [makeStack()];
      },
      deploymentsHandler: () => {
        throw new ConnectError('dep fail', Code.PermissionDenied);
      },
    });

    expect(el.textContent).toContain(S.ladeFehler);
    expect(el.textContent).toContain(TEXTE.container.fehler.offline);
    expect(el.textContent).toContain(D.ladeFehler);
    expect(el.textContent).toContain(TEXTE.container.fehler.keineBerechtigung);

    failStacks = false;
    buttonByText(el, S.erneutLaden).click();
    await settle(fixture, 6);

    expect(stackCalls()).toBe(2);
    expect(el.textContent).not.toContain(S.ladeFehler);
    expect(el.textContent).toContain('web');
  });

  it('reloads stacks and deployments when clicking refresh', async () => {
    const { fixture, el, stackCalls, deploymentCalls } = await setup();
    const initialStacks = stackCalls();
    const initialDeps = deploymentCalls();

    el.querySelector<HTMLButtonElement>(`button[aria-label="${S.aktualisieren}"]`)!.click();
    await settle(fixture, 6);

    expect(stackCalls()).toBe(initialStacks + 1);
    expect(deploymentCalls()).toBe(initialDeps + 1);
  });

  it('stops a deployment after confirmation and reports errors with detail', async () => {
    const canceled = await setup({ confirm: false });
    await canceled.fixture.componentInstance.stop(makeDeployment());
    expect(canceled.stopCalls).toEqual([]);
    TestBed.resetTestingModule();

    const ok = await setup({
      deploymentsHandler: () => [makeDeployment({ stackName: '', serverId: 'srv-unknown' })],
      serversError: new ConnectError('servers down', Code.Unavailable),
    });
    const dep = makeDeployment({ stackName: '', serverId: 'srv-unknown' });
    const initialDeps = ok.deploymentCalls();
    await ok.fixture.componentInstance.stop(dep);
    await settle(ok.fixture, 4);
    expect(ok.dialog.confirm).toHaveBeenCalledWith(
      expect.objectContaining({
        title: D.stoppenTitel('st-1', 'srv-unknown'),
        danger: true,
      }),
    );
    expect(ok.stopCalls).toHaveLength(1);
    expect(ok.stopCalls[0]).toMatchObject({ id: 'st-1', serverId: 'srv-unknown', removeVolumes: false });
    expect(ok.toast.success).toHaveBeenCalledWith(D.gestoppt('st-1', 'srv-unknown'));
    expect(ok.deploymentCalls()).toBeGreaterThan(initialDeps);
    TestBed.resetTestingModule();

    const fail = await setup({
      stopError: new ConnectError('policy block', Code.FailedPrecondition),
    });
    await fail.fixture.componentInstance.stop(makeDeployment());
    await settle(fail.fixture, 4);
    expect(fail.toast.error).toHaveBeenCalledWith(
      `${TEXTE.container.fehler.abgelehnt} (policy block)`,
      { title: D.stoppenFehler('web') },
    );
  });

  it('pauses polling while hidden, skips overlapping loads, refreshes on visible, and stops on destroy', async () => {
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    let state: DocumentVisibilityState = 'visible';
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => state });
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    const slow = deferred<ComposeDeployment[]>();
    let firstCall = true;
    try {
      const { fixture, deploymentCalls } = await setup({
        listRefreshMs: 5000,
        wait: false,
        deploymentsHandler: () => {
          if (firstCall) {
            firstCall = false;
            return slow.promise;
          }
          return [makeDeployment()];
        },
      });
      await new Promise((r) => setTimeout(r, 0));
      fixture.detectChanges();
      expect(deploymentCalls()).toBe(1);

      // Still loading: tick must not trigger an overlapping reload.
      vi.advanceTimersByTime(5000);
      await new Promise((r) => setTimeout(r, 0));
      fixture.detectChanges();
      expect(deploymentCalls()).toBe(1);

      slow.resolve([makeDeployment()]);
      await settle(fixture, 4);

      vi.advanceTimersByTime(5000);
      await settle(fixture, 4);
      expect(deploymentCalls()).toBe(2);

      state = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      vi.advanceTimersByTime(15_000);
      await settle(fixture, 4);
      expect(deploymentCalls()).toBe(2);

      state = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      await settle(fixture, 4);
      expect(deploymentCalls()).toBe(3);

      fixture.destroy();
      vi.advanceTimersByTime(10_000);
      state = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      state = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      expect(deploymentCalls()).toBe(3);
    } finally {
      vi.useRealTimers();
      if (descriptor) {
        Object.defineProperty(document, 'visibilityState', descriptor);
      } else {
        delete (document as { visibilityState?: DocumentVisibilityState }).visibilityState;
      }
    }
  });

  it('disables polling when listRefreshMs is 0', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    const { fixture, deploymentCalls } = await setup({ listRefreshMs: 0 });
    expect(deploymentCalls()).toBe(1);
    vi.advanceTimersByTime(60_000);
    await settle(fixture, 2);
    expect(deploymentCalls()).toBe(1);
  });
});
