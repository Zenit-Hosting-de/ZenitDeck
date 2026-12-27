import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  K8sNodeService,
  ListK8sNodesResponseSchema,
  type ListK8sNodesResponse,
} from '../../../gen/zenitdeck/api/v1/k8snodes_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { settle } from '../clusters/spec-helpers';
import { DrainDialog } from './drain-dialog';
import { K8sNodesApi } from './k8s-nodes-api';
import { K8sNodesTab } from './k8s-nodes-tab';
import { DEFAULT_K8S_NODES_SETTINGS, K8S_NODES_SETTINGS } from './k8s-nodes-settings';
import { testNode, testPod } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sNodes;

interface Options {
  role?: Role;
  readonly?: boolean;
  metrics?: boolean;
}

async function setup(opts: Options = {}) {
  const calls: string[] = [];
  const transport = createRouterTransport((router) =>
    router.service(K8sNodeService, {
      listNodes: (req) => {
        calls.push(`list:${req.clusterId}`);
        return {
          nodes: [
            testNode(),
            testNode({
              name: 'node-02',
              roles: [],
              ready: false,
              unschedulable: true,
              conditions: [{ type: 'Ready', status: 'False' }],
              server: undefined,
              usage: opts.metrics === false ? undefined : { cpuCores: 3.8, memoryBytes: 1n },
            }),
          ],
          metricsAvailable: opts.metrics !== false,
          metricsError: opts.metrics === false ? 'metrics-server not installed' : '',
          readonly: opts.readonly ?? false,
        };
      },
      getNode: (req) => ({ node: testNode({ name: req.name }), pods: [testPod()] }),
      cordonNode: (req) => {
        calls.push(`cordon:${req.name}`);
        return { node: testNode({ name: req.name, unschedulable: true }) };
      },
      uncordonNode: (req) => {
        calls.push(`uncordon:${req.name}`);
        return { node: testNode({ name: req.name }) };
      },
    }),
  );
  const dialog = {
    confirm: vi.fn(() => of(true)),
    open: vi.fn(() => ({ closed: of('job-1') })),
  };
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      {
        provide: K8S_NODES_SETTINGS,
        useValue: { ...DEFAULT_K8S_NODES_SETTINGS, listRefreshMs: 0, detailRefreshMs: 0 },
      },
    ],
  });
  TestBed.inject(SessionStore).set(
    create(UserSchema, { username: 'ada', role: opts.role ?? Role.OPERATOR }),
  );
  const fixture = TestBed.createComponent(K8sNodesTab);
  fixture.componentRef.setInput('clusterId', 'k1');
  await settle(fixture, 6);
  const el = fixture.nativeElement as HTMLElement;
  const component = fixture.componentInstance as unknown as {
    cordon(row: { name: string }): Promise<void>;
    uncordon(row: { name: string }): Promise<void>;
    drain(row: { name: string }): Promise<void>;
    canChange(): boolean;
  };
  return { fixture, el, calls, dialog, toast, component };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('K8sNodesTab', () => {
  it('lists nodes with status, usage, server link and schedulability', async () => {
    const { el } = await setup();
    const rows = [...el.querySelectorAll('[data-testid="k8s-node-item"]')];
    expect(rows).toHaveLength(2);
    // Not ready node first.
    expect(text(rows[0])).toContain('node-02');
    expect(text(rows[0].querySelector('[data-testid="k8s-node-status"]'))).toBe(
      T.status.nichtBereit,
    );
    expect(rows[0].querySelector('[data-testid="k8s-node-cordoned"]')).not.toBeNull();
    expect(text(rows[0])).toContain(T.ohneServer);
    expect(text(rows[0])).toContain(T.keineRolle);
    expect(text(rows[1])).toContain('control-plane');
    expect(rows[1].querySelector('a')?.getAttribute('href')).toBe('/servers/srv-1');
    expect(rows[1].querySelectorAll('[role="meter"]')).toHaveLength(2);
    expect(rows[1].querySelector('[role="meter"]')?.getAttribute('aria-valuenow')).toBe('25');
  });

  it('notes missing metrics', async () => {
    const { el } = await setup({ metrics: false });
    expect(el.querySelector('[data-testid="k8s-nodes-metrics-missing"]')).not.toBeNull();
    expect(text(el)).toContain('metrics-server not installed');
    expect(text(el)).toContain(T.ohneMetriken);
  });

  it('filters the rows', async () => {
    const { el, fixture } = await setup();
    const input = el.querySelector<HTMLInputElement>('input[type="search"]')!;
    input.value = 'web-01';
    input.dispatchEvent(new Event('input'));
    await settle(fixture);
    expect(el.querySelectorAll('[data-testid="k8s-node-item"]')).toHaveLength(1);
    input.value = 'zzz';
    input.dispatchEvent(new Event('input'));
    await settle(fixture);
    expect(text(el)).toContain(T.keinTreffer);
  });

  it.each([
    ['operator', Role.OPERATOR, false, true],
    ['reader', Role.READONLY, false, false],
    ['operator on readonly cluster', Role.OPERATOR, true, false],
  ])('%s may change nodes: %s', async (_n, role, readonly, expected) => {
    const { component } = await setup({ role, readonly });
    expect(component.canChange()).toBe(expected);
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

  it('does not cordon when the confirmation is declined', async () => {
    const { component, calls, dialog } = await setup();
    dialog.confirm.mockReturnValue(of(false));
    await component.cordon({ name: 'node-01' });
    expect(calls).not.toContain('cordon:node-01');
  });

  it('opens the node detail inline and goes back', async () => {
    const { el, fixture } = await setup();
    el.querySelector<HTMLButtonElement>(`[aria-label="${T.detailsLabel('node-01')}"]`)!.click();
    await settle(fixture, 6);
    expect(el.querySelector('app-k8s-node-detail')).not.toBeNull();
    expect(el.querySelector('[data-testid="k8s-node-item"]')).toBeNull();
    [...el.querySelectorAll('button')].find((b) => text(b).includes(T.zurueck))!.click();
    await settle(fixture, 6);
    expect(el.querySelectorAll('[data-testid="k8s-node-item"]')).toHaveLength(2);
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
});
