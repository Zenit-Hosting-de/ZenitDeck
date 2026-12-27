import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  K8sNodeService,
  ListK8sNodesResponseSchema,
  type K8sNodeItem,
  type ListK8sNodesResponse,
} from '../../../gen/zenitdeck/api/v1/k8snodes_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { TEXTE } from '../../i18n/texte';
import { buttonByText, settle } from '../clusters/spec-helpers';
import { DrainDialog } from './drain-dialog';
import { K8sNodesApi } from './k8s-nodes-api';
import {
  DEFAULT_K8S_NODES_SETTINGS,
  K8S_NODES_SETTINGS,
  type K8sNodesSettings,
} from './k8s-nodes-settings';
import { K8sNodesTab } from './k8s-nodes-tab';
import { testNode, testPod } from './testing';

const T = TEXTE.k8sNodes;

interface Options {
  role?: Role;
  readonly?: boolean;
  metrics?: boolean;
  metricsError?: string;
  nodes?: K8sNodeItem[];
  failQueue?: Error[];
  cordonErr?: Error;
  uncordonErr?: Error;
  settings?: K8sNodesSettings;
  skipInitialSettle?: boolean;
}

const defaultNodes = (metrics = true) => [
  testNode(),
  testNode({
    name: 'node-02',
    roles: [],
    ready: false,
    unschedulable: true,
    conditions: [
      { type: 'Ready', status: 'False' },
      { type: 'DiskPressure', status: 'True' },
    ],
    kubeletVersion: '',
    server: undefined,
    usage: metrics ? { cpuCores: 3.8, memoryBytes: 1n } : undefined,
  }),
];

async function setup(opts: Options = {}) {
  const calls: string[] = [];
  const pendingErrors = [...(opts.failQueue ?? [])];
  const nodes = opts.nodes ?? defaultNodes(opts.metrics !== false);
  const transport = createRouterTransport((router) =>
    router.service(K8sNodeService, {
      listNodes: (req) => {
        calls.push(`list:${req.clusterId}`);
        const queued = pendingErrors.shift();
        if (queued) {
          throw queued;
        }
        return {
          nodes,
          metricsAvailable: opts.metrics !== false,
          metricsError:
            opts.metricsError ?? (opts.metrics === false ? 'metrics-server not installed' : ''),
          readonly: opts.readonly ?? false,
        };
      },
      getNode: (req) => ({ node: testNode({ name: req.name }), pods: [testPod()] }),
      cordonNode: (req) => {
        calls.push(`cordon:${req.name}`);
        if (opts.cordonErr) {
          throw opts.cordonErr;
        }
        return { node: testNode({ name: req.name, unschedulable: true }) };
      },
      uncordonNode: (req) => {
        calls.push(`uncordon:${req.name}`);
        if (opts.uncordonErr) {
          throw opts.uncordonErr;
        }
        return { node: testNode({ name: req.name }) };
      },
    }),
  );
  const dialog = {
    confirm: vi.fn(() => of(true)),
    open: vi.fn(() => ({ closed: of('job-1') })),
  };
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      {
        provide: K8S_NODES_SETTINGS,
        useValue: opts.settings ?? {
          ...DEFAULT_K8S_NODES_SETTINGS,
          listRefreshMs: 0,
          detailRefreshMs: 0,
        },
      },
    ],
  });
  TestBed.inject(SessionStore).set(
    create(UserSchema, { username: 'ada', role: opts.role ?? Role.OPERATOR }),
  );
  const fixture = TestBed.createComponent(K8sNodesTab);
  fixture.componentRef.setInput('clusterId', 'k1');
  if (!opts.skipInitialSettle) {
    await settle(fixture, 6);
  }
  const el = fixture.nativeElement as HTMLElement;
  const component = fixture.componentInstance as unknown as {
    cordon(row: { name: string }): Promise<void>;
    uncordon(row: { name: string }): Promise<void>;
    drain(row: { name: string }): Promise<void>;
    canChange(): boolean;
    busyNode(): string;
  };
  return { fixture, el, calls, dialog, toast, component };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

async function flushFake(fixture: { detectChanges(): void }, rounds = 6): Promise<void> {
  for (let i = 0; i < rounds; i++) {
    await vi.advanceTimersByTimeAsync(0);
    fixture.detectChanges();
  }
}

describe('K8sNodesTab', () => {
  const originalVisibility = Object.getOwnPropertyDescriptor(document, 'visibilityState');

  afterEach(() => {
    vi.useRealTimers();
    if (originalVisibility) {
      Object.defineProperty(document, 'visibilityState', originalVisibility);
    } else {
      delete (document as { visibilityState?: DocumentVisibilityState }).visibilityState;
    }
  });

  function setVisibility(state: DocumentVisibilityState): void {
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => state,
    });
    document.dispatchEvent(new Event('visibilitychange'));
  }

  it('lists nodes with status, problems, usage, server link, subtitle and schedulability', async () => {
    const { el } = await setup();
    expect(text(el)).toContain(T.untertitel(2, 1));
    const rows = [...el.querySelectorAll('[data-testid="k8s-node-item"]')];
    expect(rows).toHaveLength(2);
    // Not ready node first.
    expect(text(rows[0])).toContain('node-02');
    expect(text(rows[0].querySelector('[data-testid="k8s-node-status"]'))).toBe(
      T.status.nichtBereit,
    );
    expect(text(rows[0])).toContain('DiskPressure');
    expect(rows[0].querySelector('[data-testid="k8s-node-cordoned"]')).not.toBeNull();
    expect(text(rows[0])).toContain(T.ohneServer);
    expect(text(rows[0])).toContain(T.keineRolle);
    expect(text(rows[0])).toContain(T.unbekannt);
    expect(text(rows[1])).toContain('control-plane');
    expect(rows[1].querySelector('a')?.getAttribute('href')).toBe('/servers/srv-1');
    expect(rows[1].querySelectorAll('[role="meter"]')).toHaveLength(2);
    expect(rows[1].querySelector('[role="meter"]')?.getAttribute('aria-valuenow')).toBe('25');
  });

  it('shows a loading skeleton while the initial listNodes request is pending', async () => {
    let resolveLoad!: (res: ListK8sNodesResponse) => void;
    const { fixture, el } = await setup({ skipInitialSettle: true });
    vi.spyOn(TestBed.inject(K8sNodesApi), 'listNodes').mockImplementation(
      () => new Promise((resolve) => (resolveLoad = resolve)),
    );
    fixture.detectChanges();
    await new Promise((r) => setTimeout(r, 0));
    fixture.detectChanges();
    expect(el.querySelectorAll('z-skeleton').length).toBeGreaterThan(0);

    resolveLoad(
      create(ListK8sNodesResponseSchema, { nodes: [testNode()], metricsAvailable: true }),
    );
    await settle(fixture, 6);
    expect(el.querySelectorAll('z-skeleton')).toHaveLength(0);
    expect(el.querySelectorAll('[data-testid="k8s-node-item"]')).toHaveLength(1);
    expect(text(el)).toContain(T.untertitel(1, 1));
  });

  it('shows the empty state and hides metrics-missing alert when there are no nodes', async () => {
    const { el } = await setup({ nodes: [], metrics: false });
    expect(text(el)).toContain(T.leerTitel);
    expect(text(el)).toContain(T.leerText);
    expect(el.querySelector('[data-testid="k8s-nodes-metrics-missing"]')).toBeNull();
  });

  it('shows a load error and recovers when retry is clicked', async () => {
    const { el, fixture, calls } = await setup({
      failQueue: [new ConnectError('cluster offline', Code.Unavailable)],
    });
    expect(text(el)).toContain(T.ladeFehler);
    expect(text(el)).toContain(T.fehler.offline);

    buttonByText(el, T.erneutLaden).click();
    await settle(fixture, 6);
    expect(calls).toEqual(['list:k1', 'list:k1']);
    expect(text(el)).not.toContain(T.ladeFehler);
    expect(el.querySelectorAll('[data-testid="k8s-node-item"]')).toHaveLength(2);
  });

  it('notes missing metrics with and without an error detail', async () => {
    const first = await setup({ metrics: false });
    expect(first.el.querySelector('[data-testid="k8s-nodes-metrics-missing"]')).not.toBeNull();
    expect(text(first.el)).toContain('metrics-server not installed');
    expect(text(first.el)).toContain(T.ohneMetriken);
    first.fixture.destroy();

    TestBed.resetTestingModule();
    const second = await setup({ metrics: false, metricsError: '' });
    const alert = second.el.querySelector('[data-testid="k8s-nodes-metrics-missing"]');
    expect(alert).not.toBeNull();
    expect(alert?.querySelector('span.mono-sm')).toBeNull();
  });

  it('filters the rows and reloads via the header refresh button', async () => {
    const { el, fixture, calls } = await setup();
    const input = el.querySelector<HTMLInputElement>('input[type="search"]')!;
    input.value = 'web-01';
    input.dispatchEvent(new Event('input'));
    await settle(fixture);
    expect(el.querySelectorAll('[data-testid="k8s-node-item"]')).toHaveLength(1);
    input.value = 'zzz';
    input.dispatchEvent(new Event('input'));
    await settle(fixture);
    expect(text(el)).toContain(T.keinTreffer);

    el.querySelector<HTMLButtonElement>(`[aria-label="${T.neuLaden}"]`)!.click();
    await settle(fixture, 6);
    expect(calls).toEqual(['list:k1', 'list:k1']);
  });

  it.each([
    ['admin', Role.ADMIN, false, true],
    ['operator', Role.OPERATOR, false, true],
    ['reader', Role.READONLY, false, false],
    ['admin on readonly cluster', Role.ADMIN, true, false],
    ['operator on readonly cluster', Role.OPERATOR, true, false],
  ])('%s may change nodes: %s', async (_n, role, readonly, expected) => {
    const { component } = await setup({ role, readonly });
    expect(component.canChange()).toBe(expected);
  });

  it.each([
    ['operator schedulable', Role.OPERATOR, false, 'node-01', [T.details, T.cordon, T.drain]],
    ['operator cordoned', Role.OPERATOR, false, 'node-02', [T.details, T.uncordon, T.drain]],
    ['reader', Role.READONLY, false, 'node-01', [T.details]],
    ['readonly cluster (admin)', Role.ADMIN, true, 'node-01', [T.details]],
  ])('row action menu for %s shows expected items', async (_n, role, readonly, nodeName, items) => {
    const { el, fixture } = await setup({ role, readonly });
    el.querySelector<HTMLButtonElement>(`[aria-label="${T.weitereAktionen(nodeName)}"]`)!.click();
    await settle(fixture, 4);
    const menuItems = [...document.querySelectorAll('z-menu button')].map((b) => text(b));
    expect(menuItems.every((m, i) => m.includes(items[i]))).toBe(true);
    expect(menuItems).toHaveLength(items.length);
    fixture.destroy();
  });

  it('cordons, uncordons and drains, then reloads', async () => {
    const { component, calls, dialog, toast, fixture } = await setup();
    await component.cordon({ name: 'node-01' });
    await component.uncordon({ name: 'node-02' });
    await component.drain({ name: 'node-01' });
    await settle(fixture, 6);
    expect(calls.filter((c) => !c.startsWith('list'))).toEqual([
      'cordon:node-01',
      'uncordon:node-02',
    ]);
    expect(calls.filter((c) => c.startsWith('list')).length).toBeGreaterThanOrEqual(2);
    expect(dialog.confirm).toHaveBeenCalledTimes(1);
    expect(dialog.open).toHaveBeenCalledWith(DrainDialog, {
      data: { clusterId: 'k1', nodeName: 'node-01', impact: undefined },
    });
    expect(toast.success).toHaveBeenCalledWith(T.gesperrt('node-01'));
    expect(toast.success).toHaveBeenCalledWith(T.freigegeben('node-02'));
  });

  it('does not reload or stay busy when cordon is declined, drain is canceled, or uncordon fails', async () => {
    const { component, calls, dialog, toast } = await setup({
      uncordonErr: new ConnectError('node missing', Code.NotFound),
    });
    dialog.confirm.mockReturnValue(of(false));
    await component.cordon({ name: 'node-01' });
    expect(calls).toEqual(['list:k1']);
    expect(component.busyNode()).toBe('');

    dialog.open.mockReturnValueOnce({ closed: of(undefined as unknown as string) });
    await component.drain({ name: 'node-01' });
    expect(calls).toEqual(['list:k1']);
    expect(component.busyNode()).toBe('');

    await component.uncordon({ name: 'node-02' });
    expect(calls).toEqual(['list:k1', 'uncordon:node-02']);
    expect(toast.error).toHaveBeenCalledWith(`${T.fehler.nichtGefunden} (node missing)`, {
      title: T.uncordonFehler,
    });
    expect(component.busyNode()).toBe('');
  });

  it('opens the node detail inline and reloads on going back', async () => {
    const { el, fixture, calls } = await setup();
    el.querySelector<HTMLButtonElement>(`[aria-label="${T.detailsLabel('node-01')}"]`)!.click();
    await settle(fixture, 6);
    expect(el.querySelector('app-k8s-node-detail')).not.toBeNull();
    expect(el.querySelector('[data-testid="k8s-node-item"]')).toBeNull();
    [...el.querySelectorAll('button')].find((b) => text(b).includes(T.zurueck))!.click();
    await settle(fixture, 6);
    expect(el.querySelectorAll('[data-testid="k8s-node-item"]')).toHaveLength(2);
    expect(calls.filter((c) => c === 'list:k1').length).toBeGreaterThanOrEqual(2);
  });

  it('ignores stale actions completing after clusterId changes', async () => {
    const { component, fixture, calls } = await setup();
    let resolveCordon!: (node: K8sNodeItem | undefined) => void;
    vi.spyOn(TestBed.inject(K8sNodesApi), 'cordon').mockImplementation(
      () => new Promise((resolve) => (resolveCordon = resolve)),
    );

    const action = component.cordon({ name: 'node-01' });
    await settle(fixture, 2);
    expect(component.busyNode()).toBe('node-01');

    fixture.componentRef.setInput('clusterId', 'k2');
    await settle(fixture, 6);
    const k2Lists = calls.filter((c) => c === 'list:k2').length;

    resolveCordon(testNode({ unschedulable: true }));
    await action;
    await settle(fixture, 4);
    expect(calls.filter((c) => c === 'list:k2')).toHaveLength(k2Lists);
    expect(component.busyNode()).toBe('');
  });

  it('ignores stale listNodes responses and resets inline detail when clusterId changes', async () => {
    const { el, fixture } = await setup();
    el.querySelector<HTMLButtonElement>(`[aria-label="${T.detailsLabel('node-01')}"]`)!.click();
    await settle(fixture, 6);
    expect(el.querySelector('app-k8s-node-detail')).not.toBeNull();

    let resolveFirst!: (v: ListK8sNodesResponse) => void;
    let resolveSecond!: (v: ListK8sNodesResponse) => void;
    const first = new Promise<ListK8sNodesResponse>((r) => (resolveFirst = r));
    const second = new Promise<ListK8sNodesResponse>((r) => (resolveSecond = r));
    const api = TestBed.inject(K8sNodesApi);
    vi.spyOn(api, 'listNodes').mockImplementation((clusterId) =>
      clusterId === 'k2' ? first : second,
    );

    fixture.componentRef.setInput('clusterId', 'k2');
    fixture.detectChanges();
    expect(el.querySelector('app-k8s-node-detail')).toBeNull();

    fixture.componentRef.setInput('clusterId', 'k3');
    fixture.detectChanges();

    resolveSecond(
      create(ListK8sNodesResponseSchema, {
        nodes: [testNode({ name: 'cluster-3-node' })],
        metricsAvailable: true,
      }),
    );
    await settle(fixture, 6);

    resolveFirst(
      create(ListK8sNodesResponseSchema, {
        nodes: [testNode({ name: 'stale-cluster-2-node' })],
        metricsAvailable: true,
      }),
    );
    await settle(fixture, 6);

    expect(text(el)).toContain('cluster-3-node');
    expect(text(el)).not.toContain('stale-cluster-2-node');
  });

  it('polls while visible, pauses when hidden or in inline detail, and stops on destroy', async () => {
    vi.useFakeTimers();
    setVisibility('visible');
    let calls = 0;
    let holdLoad = false;
    let resolvePending: ((res: ListK8sNodesResponse) => void) | undefined;
    const { fixture, el } = await setup({
      skipInitialSettle: true,
      settings: { ...DEFAULT_K8S_NODES_SETTINGS, listRefreshMs: 5000, detailRefreshMs: 0 },
    });
    vi.spyOn(TestBed.inject(K8sNodesApi), 'listNodes').mockImplementation(async () => {
      calls++;
      if (holdLoad) {
        return new Promise((resolve) => (resolvePending = resolve));
      }
      return create(ListK8sNodesResponseSchema, {
        nodes: defaultNodes(),
        metricsAvailable: true,
      });
    });
    fixture.detectChanges();
    await flushFake(fixture);
    expect(calls).toBe(1);

    await vi.advanceTimersByTimeAsync(5000);
    await flushFake(fixture);
    expect(calls).toBe(2);

    // Skip while loading.
    holdLoad = true;
    await vi.advanceTimersByTimeAsync(5000);
    await flushFake(fixture, 2);
    expect(calls).toBe(3);
    await vi.advanceTimersByTimeAsync(5000);
    await flushFake(fixture, 2);
    expect(calls).toBe(3);
    holdLoad = false;
    resolvePending?.(
      create(ListK8sNodesResponseSchema, { nodes: defaultNodes(), metricsAvailable: true }),
    );
    await flushFake(fixture);

    // Pause while hidden and reload immediately when returning to visible.
    setVisibility('hidden');
    await vi.advanceTimersByTimeAsync(15000);
    await flushFake(fixture, 2);
    expect(calls).toBe(3);

    setVisibility('visible');
    await flushFake(fixture);
    expect(calls).toBe(4);

    // Skip while inline detail is open.
    el.querySelector<HTMLButtonElement>(`[aria-label="${T.detailsLabel('node-01')}"]`)!.click();
    await flushFake(fixture);
    await vi.advanceTimersByTimeAsync(15000);
    await flushFake(fixture, 2);
    expect(calls).toBe(4);

    // Stop interval and visibility listener on destroy.
    fixture.destroy();
    setVisibility('hidden');
    setVisibility('visible');
    await vi.advanceTimersByTimeAsync(15000);
    expect(calls).toBe(4);
  });

  it('ignores listNodes resolving after destroy', async () => {
    let resolveLoad!: (res: ListK8sNodesResponse) => void;
    const { fixture } = await setup({ skipInitialSettle: true });
    vi.spyOn(TestBed.inject(K8sNodesApi), 'listNodes').mockImplementation(
      () => new Promise((resolve) => (resolveLoad = resolve)),
    );
    fixture.detectChanges();
    await new Promise((r) => setTimeout(r, 0));
    fixture.destroy();
    resolveLoad(create(ListK8sNodesResponseSchema, { nodes: [testNode()] }));
    await new Promise((r) => setTimeout(r, 0));
  });
});
