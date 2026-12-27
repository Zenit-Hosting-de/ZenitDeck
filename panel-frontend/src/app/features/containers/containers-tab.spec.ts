import { create } from '@bufbuild/protobuf';
import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { Subject, of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  ContainerRuntimeInfoSchema,
  ContainerService,
  type Container,
} from '../../../gen/zenitdeck/api/v1/containers_pb';
import { CapabilitiesSchema } from '../../../gen/zenitdeck/agent/v1/agent_pb';
import { ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { testServer } from '../../testing/fixtures';
import type { ContainerRow } from './container-rows';
import { CONTAINERS_SETTINGS, DEFAULT_CONTAINERS_SETTINGS } from './containers-settings';
import { ContainersTab, roleFromName, runtimeFacts } from './containers-tab';
import { testContainer } from './testing';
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

interface Setup {
  role?: Role;
  /** Capability "containers" the agent announced; undefined = no capabilities known. */
  capability?: boolean;
  connected?: boolean;
  kind?: string;
  confirm?: boolean;
  /** Result of the remove dialog. */
  removal?: { confirmName: string; force: boolean; removeVolumes: boolean } | undefined;
  stepUpResult?: boolean | undefined;
  removeHandler?: () => Promise<Record<string, never>> | Record<string, never>;
  listHandler?: (serverId: string) => Promise<{ containers: Container[] }> | { containers: Container[] };
  waitForInitial?: boolean;
  actionError?: ConnectError;
  listRefreshMs?: number;
  execMinRole?: string;
}

async function setup(o: Setup = {}) {
  const calls: Record<string, unknown>[] = [];
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = {
    confirm: vi.fn(() => of(o.confirm ?? true)),
    open: vi.fn((component: unknown) =>
      component === StepUpDialog ? { closed: of(o.stepUpResult) } : { closed: of(o.removal) },
    ),
  };
  const list = [
    testContainer({ id: 'aaa111aaa111', name: 'web', state: 'running' }),
    testContainer({
      id: 'bbb222bbb222',
      name: 'db',
      image: 'postgres:17',
      state: 'exited',
      ports: [],
    }),
  ];
  const transport = createRouterTransport((router) => {
    router.service(ServerService, {
      getServer: () => ({
        server: testServer(
          o.capability === undefined
            ? { capabilities: undefined }
            : { capabilities: create(CapabilitiesSchema, { containers: o.capability }) },
        ),
      }),
    });
    router.service(ContainerService, {
      getRuntime: () => ({
        connected: o.connected ?? true,
        runtime: create(ContainerRuntimeInfoSchema, {
          kind: o.kind ?? 'docker',
          version: '27.3.1',
          composeAvailable: true,
          composeVersion: '2.30.0',
        }),
      }),
      listContainers: (req) => {
        calls.push({ list: req.serverId, all: req.all });
        return o.listHandler ? o.listHandler(req.serverId) : { containers: list };
      },
      stopContainer: (req) => {
        calls.push({ stop: req.containerId });
        if (o.actionError) {
          throw o.actionError;
        }
        return { container: testContainer({ id: req.containerId, name: 'web', state: 'exited' }) };
      },
      startContainer: (req) => {
        calls.push({ start: req.containerId });
        return { container: testContainer({ id: req.containerId, name: 'db', state: 'running' }) };
      },
      restartContainer: (req) => {
        calls.push({ restart: req.containerId });
        if (o.actionError) {
          throw o.actionError;
        }
        return { container: testContainer({ id: req.containerId, name: 'web', state: 'running' }) };
      },
      removeContainer: (req) => {
        calls.push({
          remove: req.containerId,
          confirm: req.confirmName,
          force: req.force,
          volumes: req.removeVolumes,
        });
        return o.removeHandler ? o.removeHandler() : {};
      },
      listImages: () => ({ images: [] }),
      listVolumes: () => ({ volumes: [] }),
      listNetworks: () => ({ networks: [] }),
      inspectContainer: (req) => ({
        details: {
          container: list.find((c) => c.id === req.containerId) ?? testContainer({ id: req.containerId }),
          envKeys: [],
          mounts: [],
          command: [],
          entrypoint: [],
          networks: [],
        },
      }),
    });
  });
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
      {
        provide: CONTAINERS_SETTINGS,
        useValue: {
          ...DEFAULT_CONTAINERS_SETTINGS,
          listRefreshMs: o.listRefreshMs ?? 0,
          execMinRole: o.execMinRole ?? DEFAULT_CONTAINERS_SETTINGS.execMinRole,
        },
      },
    ],
  });
  const fixture = TestBed.createComponent(ContainersTab);
  fixture.componentRef.setInput('serverId', 'srv-1');
  fixture.componentRef.setInput('role', o.role ?? Role.ADMIN);
  if (o.waitForInitial === false) {
    fixture.detectChanges();
  } else {
    await settle(fixture);
  }
  return { fixture, el: fixture.nativeElement as HTMLElement, calls, toast, dialog };
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 4; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

function row(fixture: ComponentFixture<ContainersTab>, name: string): ContainerRow {
  const r = (fixture.componentInstance as unknown as { rows: () => ContainerRow[] })
    .rows()
    .find((x) => x.name === name);
  if (!r) {
    throw new Error(`no row ${name}`);
  }
  return r;
}

const rowNames = (el: HTMLElement) =>
  [...el.querySelectorAll('tbody tr td:first-child button')].map((b) => b.textContent?.trim());

describe('roleFromName', () => {
  const cases: [string, Role][] = [
    ['ROLE_ADMIN', Role.ADMIN],
    ['ROLE_OPERATOR', Role.OPERATOR],
    ['READONLY', Role.READONLY],
    ['bogus', Role.ADMIN],
  ];
  for (const [name, role] of cases) {
    it(name, () => expect(roleFromName(name)).toBe(role));
  }
});

describe('runtimeFacts', () => {
  const T = TEXTE.container.runtime;

  it('formats docker and podman runtimes with optional field fallbacks', () => {
    const docker = Object.fromEntries(
      runtimeFacts(
        create(ContainerRuntimeInfoSchema, {
          kind: 'docker',
          version: '27.3.1',
          apiVersion: '1.47',
          rootless: true,
          composeAvailable: true,
          composeVersion: '2.30.0',
          os: 'linux',
          arch: 'amd64',
        }),
      ).map((f) => [f.term, f.value]),
    );
    expect(docker[T.art]).toBe('Docker');
    expect(docker[T.rootless]).toBe(T.ja);
    expect(docker[T.compose]).toBe('2.30.0');
    expect(docker[T.system]).toBe('linux/amd64');

    const podman = Object.fromEntries(
      runtimeFacts(
        create(ContainerRuntimeInfoSchema, {
          kind: 'podman',
          composeAvailable: false,
        }),
      ).map((f) => [f.term, f.value]),
    );
    expect(podman[T.art]).toBe('Podman');
    expect(podman[T.version]).toBe('–');
    expect(podman[T.rootless]).toBe(T.nein);
    expect(podman[T.compose]).toBe(T.nichtVerfuegbar);
    expect(podman[T.system]).toBe('–');
  });
});

describe('ContainersTab', () => {
  let visibilityState: DocumentVisibilityState;
  let visibilityDescriptor: PropertyDescriptor | undefined;

  function setVisibility(state: DocumentVisibilityState): void {
    visibilityState = state;
    document.dispatchEvent(new Event('visibilitychange'));
  }

  beforeEach(() => {
    visibilityState = 'visible';
    visibilityDescriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState');
  });

  afterEach(() => {
    vi.useRealTimers();
    if (visibilityDescriptor) {
      Object.defineProperty(document, 'visibilityState', visibilityDescriptor);
    } else {
      delete (document as { visibilityState?: DocumentVisibilityState }).visibilityState;
    }
  });

  const runtimeCases: { name: string; setup: Setup; lists: boolean; text: string }[] = [
    { name: 'docker found', setup: {}, lists: true, text: 'Docker' },
    { name: 'capability on', setup: { capability: true }, lists: true, text: 'Docker' },
    {
      name: 'capability off by agent policy',
      setup: { capability: false },
      lists: false,
      text: TEXTE.container.runtime.deaktiviertTitel,
    },
    {
      name: 'no runtime',
      setup: { kind: '' },
      lists: false,
      text: TEXTE.container.runtime.keineTitel,
    },
    {
      name: 'agent offline',
      setup: { connected: false },
      lists: false,
      text: TEXTE.container.runtime.offlineTitel,
    },
  ];
  for (const c of runtimeCases) {
    it(`runtime: ${c.name}`, async () => {
      const { el, calls } = await setup(c.setup);
      expect(el.textContent).toContain(c.text);
      expect(calls.some((x) => 'list' in x)).toBe(c.lists);
    });
  }

  it('lists containers including stopped ones', async () => {
    const { el, calls } = await setup();
    expect(calls[0]).toEqual({ list: 'srv-1', all: true });
    expect(rowNames(el)).toEqual(['db', 'web']);
    expect(el.textContent).toContain('0.0.0.0:8080→80/tcp');
    expect(el.querySelector('[data-testid="containers-count"]')?.textContent).toContain(
      '2 Container',
    );
  });

  const roleCases: [string, Role, boolean][] = [
    ['readonly sees no actions', Role.READONLY, false],
    ['operator sees actions', Role.OPERATOR, true],
  ];
  for (const [name, role, actions] of roleCases) {
    it(name, async () => {
      const { el } = await setup({ role });
      const btn = el.querySelector(`[aria-label="${TEXTE.container.aktionenFuer('web')}"]`);
      expect(btn !== null).toBe(actions);
    });
  }

  it('stops after confirmation and reports errors', async () => {
    const ok = await setup();
    await ok.fixture.componentInstance.run(row(ok.fixture, 'web'), 'stop');
    expect(ok.dialog.confirm).toHaveBeenCalled();
    expect(ok.calls).toContainEqual({ stop: 'aaa111aaa111' });
    expect(ok.toast.success).toHaveBeenCalledWith(TEXTE.container.erfolg.stop('web'));
    TestBed.resetTestingModule();

    const cancel = await setup({ confirm: false });
    await cancel.fixture.componentInstance.run(row(cancel.fixture, 'web'), 'stop');
    expect(cancel.calls.some((c) => 'stop' in c)).toBe(false);
    TestBed.resetTestingModule();

    const fail = await setup({ actionError: new ConnectError('policy', Code.FailedPrecondition) });
    await fail.fixture.componentInstance.run(row(fail.fixture, 'web'), 'stop');
    expect(fail.toast.error).toHaveBeenCalledWith(`${TEXTE.container.fehler.abgelehnt} (policy)`, {
      title: TEXTE.container.fehlerTitel.stop('web'),
    });
  });

  it('starts without confirmation', async () => {
    const { fixture, calls, dialog } = await setup();
    await fixture.componentInstance.run(row(fixture, 'db'), 'start');
    expect(dialog.confirm).not.toHaveBeenCalled();
    expect(calls).toContainEqual({ start: 'bbb222bbb222' });
  });

  it('removes only after the name dialog', async () => {
    const dismissed = await setup({ removal: undefined });
    await dismissed.fixture.componentInstance.run(row(dismissed.fixture, 'db'), 'remove');
    expect(dismissed.calls.some((c) => 'remove' in c)).toBe(false);
    TestBed.resetTestingModule();

    const { fixture, calls, el } = await setup({
      removal: { confirmName: 'db', force: false, removeVolumes: true },
    });
    await fixture.componentInstance.run(row(fixture, 'db'), 'remove');
    await settle(fixture);
    expect(calls).toContainEqual({
      remove: 'bbb222bbb222',
      confirm: 'db',
      force: false,
      volumes: true,
    });
    expect(rowNames(el)).toEqual(['web']);
  });

  it('wraps remove in StepUp and retries after verification', async () => {
    let attempts = 0;
    const { fixture, calls, dialog, toast, el } = await setup({
      removal: { confirmName: 'db', force: false, removeVolumes: false },
      stepUpResult: true,
      removeHandler: () => {
        attempts++;
        if (attempts === 1) {
          throw new ConnectError('fresh second factor required: remove', Code.PermissionDenied);
        }
        return {};
      },
    });
    await fixture.componentInstance.run(row(fixture, 'db'), 'remove');
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(calls.filter((c) => 'remove' in c)).toHaveLength(2);
    expect(toast.error).not.toHaveBeenCalled();
    expect(toast.success).toHaveBeenCalledWith(TEXTE.container.erfolg.remove('db'));
    expect(rowNames(el)).toEqual(['web']);
  });

  it('suppresses red error toast when Step-Up is canceled on remove', async () => {
    const { fixture, calls, dialog, toast, el } = await setup({
      removal: { confirmName: 'db', force: false, removeVolumes: false },
      stepUpResult: undefined,
      removeHandler: () => {
        throw new ConnectError('fresh second factor required: remove', Code.PermissionDenied);
      },
    });
    await fixture.componentInstance.run(row(fixture, 'db'), 'remove');
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(calls.filter((c) => 'remove' in c)).toHaveLength(1);
    expect(toast.error).not.toHaveBeenCalled();
    expect(toast.success).not.toHaveBeenCalled();
    expect(rowNames(el)).toEqual(['db', 'web']);
  });

  it('ignores stale listContainers responses and clears selection when serverId changes', async () => {
    const srv1 = deferred<{ containers: Container[] }>();
    const srv2 = deferred<{ containers: Container[] }>();
    const { fixture, el, dialog, calls } = await setup({
      waitForInitial: false,
      listHandler: (serverId) => (serverId === 'srv-1' ? srv1.promise : srv2.promise),
    });
    for (let i = 0; i < 6 && !calls.some((c) => 'list' in c); i++) {
      await Promise.resolve();
      await new Promise((r) => setTimeout(r, 0));
      fixture.detectChanges();
    }
    expect(calls).toContainEqual({ list: 'srv-1', all: true });

    const removeClosed = new Subject<
      { confirmName: string; force: boolean; removeVolumes: boolean } | undefined
    >();
    dialog.open.mockReturnValue({ closed: removeClosed.asObservable() });
    const pendingRemove = fixture.componentInstance.run(
      {
        id: 'old-id',
        shortId: 'old-id',
        name: 'old-ctr',
        image: 'nginx',
        stateKey: 'running',
        state: { text: 'Läuft', badge: 'success' },
        status: '',
        ports: '',
        compose: '',
        created: undefined,
        createdText: '',
        createdTitle: '',
        ops: ['remove'],
      },
      'remove',
    );

    (fixture.componentInstance as unknown as { selected: { set: (v: unknown) => void } }).selected.set({
      id: 'old-id',
      shortId: 'old-id',
      name: 'old-ctr',
      image: 'nginx',
      stateKey: 'running',
      state: { text: 'Läuft', badge: 'success' },
      status: '',
      ports: '',
      compose: '',
      created: undefined,
      createdText: '',
      createdTitle: '',
      ops: ['remove'],
    });
    fixture.componentRef.setInput('serverId', 'srv-2');
    for (let i = 0; i < 10 && !calls.some((c) => 'list' in c && c['list'] === 'srv-2'); i++) {
      await Promise.resolve();
      await new Promise((r) => setTimeout(r, 0));
      fixture.detectChanges();
    }
    expect(
      (fixture.componentInstance as unknown as { selected: () => unknown }).selected(),
    ).toBeUndefined();
    expect(calls).toContainEqual({ list: 'srv-2', all: true });
    srv2.resolve({ containers: [testContainer({ id: 's2-1', name: 'srv2-app' })] });
    await settle(fixture);
    expect(rowNames(el)).toEqual(['srv2-app']);

    srv1.resolve({ containers: [testContainer({ id: 's1-1', name: 'stale-srv1-app' })] });
    removeClosed.next({ confirmName: 'old-ctr', force: false, removeVolumes: false });
    removeClosed.complete();
    await pendingRemove;
    await settle(fixture);

    expect(rowNames(el)).toEqual(['srv2-app']);
    expect(el.textContent).not.toContain('stale-srv1-app');
    expect(calls.some((c) => 'remove' in c)).toBe(false);
    fixture.destroy();
  });

  it('pauses polling while hidden and refreshes immediately when visible again', async () => {
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => visibilityState,
    });
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    const { fixture, calls } = await setup({ listRefreshMs: 1000 });
    const listCount = () => calls.filter((c) => 'list' in c).length;
    const initial = listCount();
    expect(initial).toBeGreaterThanOrEqual(1);

    vi.advanceTimersByTime(1000);
    await settle(fixture);
    expect(listCount()).toBe(initial + 1);

    setVisibility('hidden');
    vi.advanceTimersByTime(5000);
    await settle(fixture);
    expect(listCount()).toBe(initial + 1);

    setVisibility('visible');
    await settle(fixture);
    expect(listCount()).toBe(initial + 2);

    vi.advanceTimersByTime(1000);
    await settle(fixture);
    expect(listCount()).toBe(initial + 3);

    fixture.destroy();
    setVisibility('hidden');
    setVisibility('visible');
    vi.advanceTimersByTime(2000);
    await new Promise((r) => setTimeout(r, 0));
    expect(listCount()).toBe(initial + 3);
  });

  it('restarts only after confirmation and clears selection when removing the selected container', async () => {
    const { fixture, calls, dialog, toast } = await setup({
      removal: { confirmName: 'web', force: true, removeVolumes: false },
    });
    await fixture.componentInstance.run(row(fixture, 'web'), 'restart');
    expect(dialog.confirm).toHaveBeenCalled();
    expect(calls).toContainEqual({ restart: 'aaa111aaa111' });
    expect(toast.success).toHaveBeenCalledWith(TEXTE.container.erfolg.restart('web'));

    const selectBtn = fixture.nativeElement.querySelector(
      `button[aria-label="${TEXTE.container.detailsOeffnen('web')}"]`,
    ) as HTMLButtonElement;
    selectBtn.click();
    await settle(fixture);
    expect(fixture.nativeElement.querySelector('[data-testid="container-detail"]')).not.toBeNull();

    await fixture.componentInstance.run(row(fixture, 'web'), 'remove');
    await settle(fixture);
    expect(fixture.nativeElement.querySelector('[data-testid="container-detail"]')).toBeNull();
  });

  it('shows error toast when Step-Up retry fails with a non-MFA error', async () => {
    let attempts = 0;
    const { fixture, calls, toast } = await setup({
      removal: { confirmName: 'db', force: false, removeVolumes: false },
      stepUpResult: true,
      removeHandler: () => {
        attempts++;
        if (attempts === 1) {
          throw new ConnectError('fresh second factor required: remove', Code.PermissionDenied);
        }
        throw new ConnectError('still blocked', Code.FailedPrecondition);
      },
    });
    await fixture.componentInstance.run(row(fixture, 'db'), 'remove');
    expect(calls.filter((c) => 'remove' in c)).toHaveLength(2);
    expect(toast.error).toHaveBeenCalledWith(`${TEXTE.container.fehler.abgelehnt} (still blocked)`, {
      title: TEXTE.container.fehlerTitel.remove('db'),
    });
  });

  const execRoleCases: [string, Role, string, boolean][] = [
    ['ADMIN sees terminal tab with ROLE_ADMIN minimum', Role.ADMIN, 'ROLE_ADMIN', true],
    ['OPERATOR hides terminal tab with ROLE_ADMIN minimum', Role.OPERATOR, 'ROLE_ADMIN', false],
    ['OPERATOR sees terminal tab with ROLE_OPERATOR minimum', Role.OPERATOR, 'ROLE_OPERATOR', true],
    ['READONLY hides terminal tab with ROLE_OPERATOR minimum', Role.READONLY, 'ROLE_OPERATOR', false],
  ];
  for (const [name, role, execMinRole, seesTerminal] of execRoleCases) {
    it(`exec RBAC: ${name}`, async () => {
      const { fixture, el } = await setup({ role, execMinRole });
      const btn = el.querySelector(
        `button[aria-label="${TEXTE.container.detailsOeffnen('web')}"]`,
      ) as HTMLButtonElement;
      btn.click();
      await settle(fixture);
      const detail = el.querySelector('[data-testid="container-detail"]');
      expect(detail?.textContent?.includes(TEXTE.container.detail.tabs.terminal) ?? false).toBe(
        seesTerminal,
      );
      fixture.destroy();
    });
  }

  it('handles search empty match/reset, too-long validation, showAll toggle, and empty list', async () => {
    const { fixture, el, calls } = await setup();
    const search = el.querySelector('#containers-search') as HTMLInputElement;
    search.value = 'no-such-container';
    search.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    expect(el.textContent).toContain(TEXTE.container.keinTrefferTitel);

    const resetBtn = [...el.querySelectorAll('button')].find(
      (b) => b.textContent?.trim() === TEXTE.container.sucheZuruecksetzen,
    ) as HTMLButtonElement;
    resetBtn.click();
    fixture.detectChanges();
    expect(rowNames(el)).toEqual(['db', 'web']);

    search.value = 'x'.repeat(DEFAULT_CONTAINERS_SETTINGS.searchMaxLength + 1);
    search.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    expect(el.textContent).toContain(
      TEXTE.container.sucheZuLang(DEFAULT_CONTAINERS_SETTINGS.searchMaxLength),
    );
    // Overlong search disables filtering instead of wiping the table.
    expect(rowNames(el)).toEqual(['db', 'web']);

    const showAll = el.querySelector('z-checkbox input[type="checkbox"]') as HTMLInputElement;
    showAll.click();
    await settle(fixture);
    expect(calls).toContainEqual({ list: 'srv-1', all: false });
    TestBed.resetTestingModule();

    const empty = await setup({ listHandler: () => ({ containers: [] }) });
    expect(empty.el.textContent).toContain(TEXTE.container.leerTitel);
  });

  it('shows load error with retry and lazily mounts images, volumes, and networks tabs', async () => {
    let attempts = 0;
    const { fixture, el } = await setup({
      listHandler: () => {
        attempts++;
        if (attempts === 1) {
          throw new ConnectError('agent down', Code.Unavailable);
        }
        return { containers: [testContainer({ id: 'r1', name: 'recovered' })] };
      },
    });
    expect(el.textContent).toContain(TEXTE.container.ladeFehlerTitel);
    const retryBtn = [...el.querySelectorAll('button')].find(
      (b) => b.textContent?.trim() === TEXTE.container.erneutLaden,
    ) as HTMLButtonElement;
    retryBtn.click();
    await settle(fixture);
    expect(rowNames(el)).toEqual(['recovered']);

    for (const [label, selector] of [
      [TEXTE.container.tabs.images, 'app-container-images'],
      [TEXTE.container.tabs.volumes, 'app-container-volumes'],
      [TEXTE.container.tabs.netzwerke, 'app-container-networks'],
    ] as const) {
      const tab = [...el.querySelectorAll('[role="tab"]')].find(
        (b) => b.textContent?.trim() === label,
      ) as HTMLButtonElement;
      tab.click();
      await settle(fixture);
      expect(el.querySelector(selector)).not.toBeNull();
    }
  });
});
