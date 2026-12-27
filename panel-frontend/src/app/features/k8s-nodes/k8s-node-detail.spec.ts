import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  GetK8sNodeResponseSchema,
  K8sNodeService,
  type GetK8sNodeResponse,
  type K8sNodeItem,
  type K8sNodePodItem,
} from '../../../gen/zenitdeck/api/v1/k8snodes_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { TEXTE } from '../../i18n/texte';
import { buttonByText, label, settle } from '../clusters/spec-helpers';
import { DrainDialog } from './drain-dialog';
import { K8sNodeDetail } from './k8s-node-detail';
import { K8sNodesApi } from './k8s-nodes-api';
import {
  DEFAULT_K8S_NODES_SETTINGS,
  K8S_NODES_SETTINGS,
  type K8sNodesSettings,
} from './k8s-nodes-settings';
import { LabelsDialog } from './labels-dialog';
import { TaintsDialog } from './taints-dialog';
import { testNode, testPod } from './testing';

const T = TEXTE.k8sNodes;

interface SetupOptions {
  role?: Role;
  readonly?: boolean;
  fail?: boolean;
  failQueue?: Error[];
  node?: K8sNodeItem;
  omitNode?: boolean;
  pods?: K8sNodePodItem[];
  settings?: K8sNodesSettings;
  cordonErr?: Error;
  uncordonErr?: Error;
  confirmResult?: boolean;
  dialogResult?: unknown;
  showBack?: boolean;
  skipInitialSettle?: boolean;
}

const defaultNode = () =>
  testNode({
    unschedulable: true,
    conditions: [
      { type: 'Ready', status: 'True', reason: 'KubeletReady' },
      {
        type: 'DiskPressure',
        status: 'True',
        reason: 'KubeletHasDiskPressure',
        message: 'disk full',
      },
    ],
    taints: [
      { key: 'node.kubernetes.io/unschedulable', effect: 'NoSchedule', protected: true },
      { key: 'dedicated', value: 'db', effect: 'NoExecute' },
    ],
  });

const defaultPods = () => [
  testPod(),
  testPod({ name: 'ds-1', ownerKind: 'DaemonSet', ownerName: 'ds' }),
  testPod({
    name: 'crash',
    reason: 'CrashLoopBackOff',
    restarts: 7,
    ready: false,
    usesEmptyDir: true,
  }),
];

async function setup(opts: SetupOptions = {}) {
  const calls: string[] = [];
  const pendingErrors = [...(opts.failQueue ?? [])];
  const node = opts.node ?? defaultNode();
  const pods = opts.pods ?? defaultPods();
  const transport = createRouterTransport((router) =>
    router.service(K8sNodeService, {
      getNode: (req) => {
        calls.push(`get:${req.clusterId}:${req.name}`);
        const queued = pendingErrors.shift();
        if (queued) {
          throw queued;
        }
        if (opts.fail) {
          throw new ConnectError('node "x" not found', Code.NotFound);
        }
        return {
          node: opts.omitNode ? undefined : node,
          pods,
          readonly: opts.readonly ?? false,
        };
      },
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
        return { node: testNode({ name: req.name, unschedulable: false }) };
      },
    }),
  );
  const dialog = {
    confirm: vi.fn(() => of(opts.confirmResult ?? true)),
    open: vi.fn(() => ({ closed: of(opts.dialogResult) })),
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
        useValue: opts.settings ?? { ...DEFAULT_K8S_NODES_SETTINGS, detailRefreshMs: 0 },
      },
    ],
  });
  TestBed.inject(SessionStore).set(
    create(UserSchema, { username: 'ada', role: opts.role ?? Role.OPERATOR }),
  );
  const fixture = TestBed.createComponent(K8sNodeDetail);
  fixture.componentRef.setInput('clusterId', 'k1');
  fixture.componentRef.setInput('nodeName', 'node-01');
  if (opts.showBack !== undefined) {
    fixture.componentRef.setInput('showBack', opts.showBack);
  }
  if (!opts.skipInitialSettle) {
    await settle(fixture, 6);
  }
  const el = fixture.nativeElement as HTMLElement;
  return { fixture, el, calls, dialog, toast };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

async function flushFake(fixture: { detectChanges(): void }, rounds = 6): Promise<void> {
  for (let i = 0; i < rounds; i++) {
    await vi.advanceTimersByTimeAsync(0);
    fixture.detectChanges();
  }
}

describe('K8sNodeDetail', () => {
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

  it('shows state, server, conditions, labels, taints and pods', async () => {
    const { el, calls } = await setup();
    expect(calls).toEqual(['get:k1:node-01']);
    expect(text(el.querySelector('[data-testid="k8s-node-detail-status"]'))).toBe(T.status.bereit);
    expect(text(el)).toContain(T.detail.gesperrtTitel);
    expect(el.querySelector('[data-testid="k8s-node-server-link"]')?.getAttribute('href')).toBe(
      '/servers/srv-1',
    );
    const conditions = [...el.querySelectorAll('[data-testid="k8s-node-condition"]')].map(text);
    expect(conditions[0]).toContain('Ready');
    expect(conditions[1]).toContain('disk full');
    expect(text(el.querySelector('[data-testid="k8s-node-labels"]'))).toContain('env=prod');
    expect(text(el.querySelector('[data-testid="k8s-node-taints"]'))).toContain(
      'dedicated=db:NoExecute',
    );
    const pods = [...el.querySelectorAll('[data-testid="k8s-node-pod"]')].map(text);
    expect(pods).toHaveLength(3);
    expect(pods.join('|')).toContain('CrashLoopBackOff');
    expect(text(el.querySelector('[data-testid="k8s-node-metrics"]'))).toContain('3 von 110');
  });

  it('shows a loading skeleton while the initial getNode request is pending', async () => {
    let resolveLoad!: (res: GetK8sNodeResponse) => void;
    const { fixture, el } = await setup({ skipInitialSettle: true });
    vi.spyOn(TestBed.inject(K8sNodesApi), 'getNode').mockImplementation(
      () => new Promise((resolve) => (resolveLoad = resolve)),
    );
    fixture.detectChanges();
    await new Promise((r) => setTimeout(r, 0));
    fixture.detectChanges();
    expect(el.querySelectorAll('z-skeleton').length).toBeGreaterThan(0);

    resolveLoad(create(GetK8sNodeResponseSchema, { node: defaultNode(), pods: [], readonly: false }));
    await settle(fixture, 6);
    expect(el.querySelectorAll('z-skeleton')).toHaveLength(0);
    expect(el.querySelector('[data-testid="k8s-node-detail-status"]')).not.toBeNull();
  });

  it('renders empty states when conditions, labels, taints, pods, server and metrics are missing', async () => {
    const emptyNode = testNode({
      conditions: [],
      labels: {},
      taints: [],
      server: undefined,
      usage: undefined,
      allocatable: undefined,
      createdAt: undefined,
      kubeletVersion: '',
      osImage: '',
      kernelVersion: '',
      containerRuntimeVersion: '',
      architecture: '',
      internalIp: '',
      externalIp: '',
      podCidr: '',
      podCount: 0,
    });
    const { el } = await setup({ node: emptyNode, pods: [] });
    expect(text(el)).toContain(T.detail.keineZustaende);
    expect(text(el)).toContain(T.detail.keineLabels);
    expect(text(el)).toContain(T.detail.keineTaints);
    expect(text(el)).toContain(T.detail.keinePods);
    expect(el.querySelector('[data-testid="k8s-node-server-link"]')).toBeNull();
    expect(text(el.querySelector('[data-testid="k8s-node-metrics"]'))).toContain(T.ohneMetriken);
    expect(el.querySelector('z-pagination')).toBeNull();
  });

  it.each([
    ['admin', Role.ADMIN, false, true],
    ['operator', Role.OPERATOR, false, true],
    ['reader', Role.READONLY, false, false],
    ['readonly cluster (admin)', Role.ADMIN, true, false],
    ['readonly cluster (operator)', Role.OPERATOR, true, false],
  ])('%s sees the actions: %s', async (_n, role, readonly, visible) => {
    const { el } = await setup({ role, readonly });
    const labels = [...el.querySelectorAll('button')].map(label);
    expect(labels.includes(T.drain)).toBe(visible);
    expect(labels.includes(T.detail.labelsBearbeiten)).toBe(visible);
    expect(labels.includes(T.detail.taintsBearbeiten)).toBe(visible);
  });

  it('controls the back button via showBack and emits back when clicked', async () => {
    const { fixture, el } = await setup({ showBack: true });
    let emitted = 0;
    fixture.componentInstance.back.subscribe(() => emitted++);
    buttonByText(el, T.zurueck).click();
    expect(emitted).toBe(1);

    fixture.componentRef.setInput('showBack', false);
    await settle(fixture, 2);
    expect([...el.querySelectorAll('button')].map(label)).not.toContain(T.zurueck);
  });

  it('cordons a schedulable node after confirmation and skips when declined', async () => {
    const schedulable = testNode({ unschedulable: false });
    const { el, fixture, calls, dialog, toast } = await setup({
      node: schedulable,
      confirmResult: false,
    });
    expect(text(el)).not.toContain(T.detail.gesperrtTitel);
    expect([...el.querySelectorAll('button')].map(label)).toContain(T.cordon);
    expect([...el.querySelectorAll('button')].map(label)).not.toContain(T.uncordon);

    buttonByText(el, T.cordon).click();
    await settle(fixture, 6);
    expect(calls.filter((c) => c.startsWith('cordon:'))).toEqual([]);
    expect(calls).toEqual(['get:k1:node-01']);

    dialog.confirm.mockReturnValue(of(true));
    buttonByText(el, T.cordon).click();
    await settle(fixture, 6);
    expect(calls).toContain('cordon:node-01');
    expect(calls.filter((c) => c.startsWith('get:')).length).toBeGreaterThanOrEqual(2);
    expect(toast.success).toHaveBeenCalledWith(T.gesperrt('node-01'));
  });

  it('handles cordon and uncordon failures without reloading', async () => {
    const { el, fixture, calls, toast } = await setup({
      uncordonErr: new ConnectError('cluster is readonly', Code.FailedPrecondition),
    });
    buttonByText(el, T.uncordon).click();
    await settle(fixture, 6);
    expect(calls).toEqual(['get:k1:node-01', 'uncordon:node-01']);
    expect(toast.error).toHaveBeenCalledWith(`${T.fehler.nurLesen} (cluster is readonly)`, {
      title: T.uncordonFehler,
    });
    expect(buttonByText(el, T.uncordon).disabled).toBe(false);
  });

  it('uncordons and opens drain, label and taint dialogs with accurate impact', async () => {
    const { el, fixture, calls, dialog } = await setup({
      pods: [
        ...defaultPods(),
        testPod({ name: 'mirror-1', mirror: true }),
        testPod({ name: 'done-1', phase: 'Succeeded' }),
        testPod({ name: 'failed-1', phase: 'Failed' }),
        testPod({ name: 'bare-1', ownerKind: '' }),
      ],
    });
    buttonByText(el, T.uncordon).click();
    await settle(fixture, 6);
    expect(calls).toContain('uncordon:node-01');

    buttonByText(el, T.drain).click();
    await settle(fixture, 6);
    expect(dialog.open).toHaveBeenCalledWith(DrainDialog, {
      data: {
        clusterId: 'k1',
        nodeName: 'node-01',
        impact: { pods: 3, emptyDir: 1, unmanaged: 1 },
      },
    });

    buttonByText(el, T.detail.labelsBearbeiten).click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(
      LabelsDialog,
      expect.objectContaining({
        data: expect.objectContaining({ nodeName: 'node-01' }),
      }),
    );
    buttonByText(el, T.detail.taintsBearbeiten).click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(
      TaintsDialog,
      expect.objectContaining({
        data: expect.objectContaining({ clusterId: 'k1', nodeName: 'node-01' }),
      }),
    );
  });

  it('immediately displays updated labels and taints returned by dialogs', async () => {
    const { el, fixture, dialog } = await setup();
    const withNewLabel = testNode({ labels: { tier: 'edge' } });
    dialog.open.mockReturnValueOnce({ closed: of(withNewLabel) });
    buttonByText(el, T.detail.labelsBearbeiten).click();
    await settle(fixture, 4);
    expect(text(el.querySelector('[data-testid="k8s-node-labels"]'))).toContain('tier=edge');

    const withNewTaint = testNode({
      labels: { tier: 'edge' },
      taints: [{ key: 'gpu', value: 'yes', effect: 'NoSchedule' }],
    });
    dialog.open.mockReturnValueOnce({ closed: of(withNewTaint) });
    buttonByText(el, T.detail.taintsBearbeiten).click();
    await settle(fixture, 4);
    expect(text(el.querySelector('[data-testid="k8s-node-taints"]'))).toContain(
      'gpu=yes:NoSchedule',
    );
  });

  it('paginates pods when there are more pods than podsPageSize', async () => {
    const pods = Array.from({ length: 5 }, (_, i) => testPod({ name: `pod-${i + 1}` }));
    const { el, fixture } = await setup({
      pods,
      settings: { ...DEFAULT_K8S_NODES_SETTINGS, detailRefreshMs: 0, podsPageSize: 2 },
    });
    expect(el.querySelector('z-pagination')).not.toBeNull();
    expect([...el.querySelectorAll('[data-testid="k8s-node-pod"]')].map(text)).toHaveLength(2);
    expect(text(el)).toContain('pod-1');
    expect(text(el)).not.toContain('pod-3');

    const nextBtn = el.querySelector<HTMLButtonElement>(
      'z-pagination button[aria-label*="Nächste"], z-pagination button:last-of-type',
    )!;
    nextBtn.click();
    await settle(fixture, 2);
    expect(text(el)).toContain('pod-3');
    expect(text(el)).not.toContain('pod-1');

    nextBtn.click();
    await settle(fixture, 2);
    expect([...el.querySelectorAll('[data-testid="k8s-node-pod"]')]).toHaveLength(1);
    expect(text(el)).toContain('pod-5');
  });

  it('reloads when clusterId or nodeName changes and via the refresh button', async () => {
    const { el, fixture, calls } = await setup();
    expect(calls).toEqual(['get:k1:node-01']);

    el.querySelector<HTMLButtonElement>(`[aria-label="${T.neuLaden}"]`)!.click();
    await settle(fixture, 6);
    expect(calls).toEqual(['get:k1:node-01', 'get:k1:node-01']);

    fixture.componentRef.setInput('clusterId', 'k2');
    fixture.componentRef.setInput('nodeName', 'node-02');
    await settle(fixture, 6);
    expect(calls).toEqual(['get:k1:node-01', 'get:k1:node-01', 'get:k2:node-02']);
  });

  it('shows a load error and recovers on retry', async () => {
    const { el, fixture, calls } = await setup({
      failQueue: [new ConnectError('node "x" not found', Code.NotFound)],
    });
    expect(text(el)).toContain(T.detail.ladeFehler);
    expect(text(el)).toContain(T.fehler.nichtGefunden);

    buttonByText(el, T.erneutLaden).click();
    await settle(fixture, 6);
    expect(calls).toEqual(['get:k1:node-01', 'get:k1:node-01']);
    expect(text(el)).not.toContain(T.detail.ladeFehler);
    expect(el.querySelector('[data-testid="k8s-node-detail-status"]')).not.toBeNull();
  });

  it('shows a load error when getNode returns no node payload', async () => {
    const { el } = await setup({ omitNode: true });
    expect(text(el)).toContain(T.detail.ladeFehler);
  });

  it('polls while visible, pauses when hidden, skips while busy/loading and stops on destroy', async () => {
    vi.useFakeTimers();
    setVisibility('visible');
    let calls = 0;
    let resolvePending: ((res: GetK8sNodeResponse) => void) | undefined;
    let holdLoad = false;
    const { fixture } = await setup({
      skipInitialSettle: true,
      settings: { ...DEFAULT_K8S_NODES_SETTINGS, detailRefreshMs: 5000 },
    });
    vi.spyOn(TestBed.inject(K8sNodesApi), 'getNode').mockImplementation(async () => {
      calls++;
      if (holdLoad) {
        return new Promise((resolve) => (resolvePending = resolve));
      }
      return create(GetK8sNodeResponseSchema, {
        node: defaultNode(),
        pods: [],
        readonly: false,
      });
    });
    fixture.detectChanges();
    await flushFake(fixture);
    expect(calls).toBe(1);

    await vi.advanceTimersByTimeAsync(5000);
    await flushFake(fixture);
    expect(calls).toBe(2);

    // Skip while a load is already in flight.
    holdLoad = true;
    await vi.advanceTimersByTimeAsync(5000);
    await flushFake(fixture, 2);
    expect(calls).toBe(3);
    await vi.advanceTimersByTimeAsync(5000);
    await flushFake(fixture, 2);
    expect(calls).toBe(3);
    holdLoad = false;
    resolvePending?.(
      create(GetK8sNodeResponseSchema, { node: defaultNode(), pods: [], readonly: false }),
    );
    await flushFake(fixture);

    // Skip while an action (busy) is running.
    let finishCordon!: () => void;
    vi.spyOn(TestBed.inject(K8sNodesApi), 'cordon').mockImplementation(
      () => new Promise((resolve) => (finishCordon = () => resolve(defaultNode()))),
    );
    const component = fixture.componentInstance as unknown as { cordon(): Promise<void> };
    const cordonPromise = component.cordon();
    await flushFake(fixture, 2);
    const callsWhileBusy = calls;
    await vi.advanceTimersByTimeAsync(5000);
    await flushFake(fixture, 2);
    expect(calls).toBe(callsWhileBusy);
    finishCordon();
    await cordonPromise;
    await flushFake(fixture);
    const callsAfterAction = calls;

    // Pause while hidden and refresh immediately when visible again.
    setVisibility('hidden');
    await vi.advanceTimersByTimeAsync(15000);
    await flushFake(fixture, 2);
    expect(calls).toBe(callsAfterAction);

    setVisibility('visible');
    await flushFake(fixture);
    expect(calls).toBe(callsAfterAction + 1);

    // Stop interval and visibility listener on destroy.
    const callsAtDestroy = calls;
    fixture.destroy();
    setVisibility('hidden');
    setVisibility('visible');
    await vi.advanceTimersByTimeAsync(15000);
    expect(calls).toBe(callsAtDestroy);
  });
});
