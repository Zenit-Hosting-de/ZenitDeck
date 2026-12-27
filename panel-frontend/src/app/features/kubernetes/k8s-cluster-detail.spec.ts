import { TestBed } from '@angular/core/testing';
import { By } from '@angular/platform-browser';
import { Router, provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  GetK8sClusterResponseSchema,
  K8sClusterStatus,
  KubernetesService,
  type GetK8sClusterResponse,
} from '../../../gen/zenitdeck/api/v1/kubernetes_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { K8sExplorerTab } from '../k8s-explorer/k8s-explorer-tab';
import { SessionStore } from '../../core/auth/session-store';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { label, settle } from '../clusters/spec-helpers';
import { CleanupDialog } from './cleanup-dialog';
import { K8sClusterDetail } from './k8s-cluster-detail';
import { KubeconfigDialog } from './kubeconfig-dialog';
import { KubernetesApi } from './kubernetes-api';
import { DEFAULT_KUBERNETES_SETTINGS, KUBERNETES_SETTINGS } from './kubernetes-settings';
import { testK8sCluster, testMembership } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.kubernetes;

async function setup(
  role: Role,
  cluster = testK8sCluster(),
  inputs: Readonly<Record<string, string>> = {},
) {
  const calls: string[] = [];
  const transport = createRouterTransport((router) =>
    router.service(KubernetesService, {
      getCluster: () => ({
        cluster,
        memberships: [testMembership()],
        unlinkedNodes: ['node-02', 'node-03'],
        suggestions: [
          {
            nodeName: 'node-02',
            serverId: 'srv-2',
            serverName: 'web-02',
            matchedBy: 'ip_hostname',
            role: 'worker',
          },
        ],
      }),
      confirmNodeLink: (req) => {
        calls.push(`link:${req.nodeName}:${req.serverId}:${req.role}`);
        return { membership: testMembership({ serverId: req.serverId, nodeName: req.nodeName }) };
      },
      unlinkNode: (req) => {
        calls.push(`unlink:${req.serverId}`);
        return {};
      },
      deleteCluster: (req) => {
        calls.push(`delete:${req.id}:${req.confirmName}`);
        return { cleanupCommand: 'kubectl delete namespace zenitdeck-system' };
      },
      listKubeconfigTokens: () => ({ tokens: [] }),
      listRoleBindings: () => ({ bindings: [], drift: [], managed: true }),
    }),
  );
  const dialog = {
    confirm: vi.fn(() => of(true)),
    open: vi.fn(() => ({ closed: of(true) })),
  };
  const toast = { success: vi.fn(), error: vi.fn(), warning: vi.fn() };
  const stepUp = { run: vi.fn(<R>(action: () => Promise<R>) => action()) };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      { provide: StepUp, useValue: stepUp },
      {
        provide: KUBERNETES_SETTINGS,
        useValue: { ...DEFAULT_KUBERNETES_SETTINGS, detailRefreshMs: 0 },
      },
    ],
  });
  TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role }));
  const navigate = vi.spyOn(TestBed.inject(Router), 'navigate').mockResolvedValue(true);
  const fixture = TestBed.createComponent(K8sClusterDetail);
  fixture.componentRef.setInput('id', 'k1');
  for (const [name, value] of Object.entries(inputs)) {
    fixture.componentRef.setInput(name, value);
  }
  await settle(fixture, 6);
  const el = fixture.nativeElement as HTMLElement;
  const openTab = async (name: string) => {
    [...el.querySelectorAll<HTMLButtonElement>('[role="tab"]')]
      .find((b) => b.textContent?.trim() === name)!
      .click();
    await settle(fixture, 6);
  };
  const byLabel = (aria: string) => el.querySelector<HTMLButtonElement>(`[aria-label="${aria}"]`);
  return { fixture, el, calls, dialog, toast, stepUp, navigate, openTab, byLabel };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('K8sClusterDetail', () => {
  it('shows health, agent and nodes with linked servers', async () => {
    const { el } = await setup(Role.READONLY);
    expect(text(el.querySelector('h1'))).toBe('prod');
    expect(text(el.querySelector('[data-testid="k8s-status"]'))).toBe(T.status.online);
    const metrics = text(el.querySelector('[data-testid="k8s-metrics"]'));
    expect(metrics).toContain(T.zustand.apiErreichbar);
    expect(metrics).toContain('v1.31.2+k3s1');
    expect(metrics).toContain('3 von 3');
    expect(metrics).toContain(T.zustand.agentVerbunden);
    const nodes = [...el.querySelectorAll('[data-testid="k8s-node-row"]')];
    expect(nodes.map(text)).toEqual([
      expect.stringContaining('node-01'),
      expect.stringContaining(T.nodes.vorschlag('web-02', 'IP und Hostname')),
      expect.stringContaining(T.nodes.ohneServer),
    ]);
    expect(nodes[0].querySelector('a')?.getAttribute('href')).toBe('/servers/srv-1');
    // Readers neither link nor delete.
    expect([...el.querySelectorAll('button')].map(label)).not.toContain(T.nodes.verknuepfen);
    expect(el.querySelector(`[aria-label="${T.weitereAktionen}"]`)).toBeNull();
  });

  it('warns about a pending agent and hides the kubeconfig download', async () => {
    const { el } = await setup(
      Role.ADMIN,
      testK8sCluster({ status: K8sClusterStatus.PENDING, agentConnected: false, healthError: 'x' }),
    );
    expect(el.textContent).toContain(T.zustand.wartetTitel);
    expect(text(el.querySelector('[data-testid="k8s-health-error"]'))).toContain('x');
    expect([...el.querySelectorAll('button')].map(label)).not.toContain(T.kubeconfigHerunterladen);
  });

  it('lets operators confirm and remove node links', async () => {
    const { fixture, calls, toast, byLabel } = await setup(Role.OPERATOR);
    byLabel(T.nodes.verknuepfenLabel('node-02', 'web-02'))!.click();
    await settle(fixture, 6);
    byLabel(T.nodes.trennenLabel('node-01'))!.click();
    await settle(fixture, 6);
    expect(calls).toEqual(['link:node-02:srv-2:worker', 'unlink:srv-1']);
    expect(toast.success).toHaveBeenCalledWith(T.nodes.verknuepft('node-02', 'web-02'));
  });

  it('opens the kubeconfig dialog and reloads the tokens', async () => {
    const { el, fixture, dialog, openTab } = await setup(Role.READONLY);
    await openTab(T.tab.zugang);
    expect(el.querySelector('app-k8s-kubeconfig-tokens')).not.toBeNull();
    [...el.querySelectorAll('button')].find((b) => label(b) === T.kubeconfigHerunterladen)!.click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(KubeconfigDialog, {
      data: { clusterId: 'k1', clusterName: 'prod' },
    });
  });

  it('mounts the RBAC tab on first visit', async () => {
    const { el, openTab } = await setup(Role.READONLY);
    expect(el.querySelector('app-k8s-rbac-panel')).toBeNull();
    await openTab(T.tab.rbac);
    expect(el.querySelector('app-k8s-rbac-panel')).not.toBeNull();
  });

  it.each([
    {
      origin: 'imported',
      tabs: ['Übersicht', 'Nodes', 'Monitoring', 'Ressourcen', 'Helm', 'Velero', 'Zugang', 'RBAC'],
    },
    {
      origin: 'provisioned',
      tabs: [
        'Übersicht',
        'Nodes',
        'Monitoring',
        'Ressourcen',
        'Helm',
        'Velero',
        TEXTE.k8sProvisioning.verwaltung.titel,
        'Zugang',
        'RBAC',
      ],
    },
  ])('shows the tabs of an $origin cluster', async ({ origin, tabs }) => {
    const { el } = await setup(Role.READONLY, testK8sCluster({ origin }));
    expect([...el.querySelectorAll('[role="tab"]')].map((t) => text(t))).toEqual(tabs);
  });

  it.each([
    {
      name: 'a pod',
      inputs: { group: 'core', version: 'v1', plural: 'pods', namespace: 'web', name: 'api-1' },
      focus: { key: '/pods', namespace: 'web', name: 'api-1' },
    },
    {
      name: 'a cluster-wide object',
      inputs: {
        group: 'rbac.authorization.k8s.io',
        version: 'v1',
        plural: 'clusterroles',
        namespace: '-',
        name: 'view',
      },
      focus: { key: 'rbac.authorization.k8s.io/clusterroles', namespace: '', name: 'view' },
    },
  ])('opens the resources tab on $name from the deep link', async ({ inputs, focus }) => {
    const { fixture } = await setup(Role.OPERATOR, testK8sCluster(), inputs);
    const explorer = fixture.debugElement.query(By.directive(K8sExplorerTab));
    expect(explorer).not.toBeNull();
    expect((explorer.componentInstance as K8sExplorerTab).focus()).toEqual(focus);
    expect((explorer.componentInstance as K8sExplorerTab).readonly()).toBe(false);
  });

  it('deletes the cluster with name confirmation and step-up, then shows the cleanup', async () => {
    const { fixture, calls, dialog, stepUp, navigate, toast } = await setup(Role.ADMIN);
    (fixture.componentInstance as unknown as { remove(): Promise<void> }).remove();
    await settle(fixture, 6);
    expect(dialog.confirm).toHaveBeenCalledWith(
      expect.objectContaining({ requireText: 'prod', danger: true }),
    );
    expect(stepUp.run).toHaveBeenCalledTimes(1);
    expect(calls).toEqual(['delete:k1:prod']);
    expect(toast.success).toHaveBeenCalledWith(T.geloescht('prod'));
    expect(navigate).toHaveBeenCalledWith(['/kubernetes']);
    expect(dialog.open).toHaveBeenCalledWith(CleanupDialog, {
      data: { command: 'kubectl delete namespace zenitdeck-system' },
    });
  });

  it.each([
    ['declined', false, undefined, 0, 0],
    ['step-up canceled', true, new StepUpCanceledError(), 0, 0],
    ['failed', true, new ConnectError('nope', Code.PermissionDenied), 0, 1],
  ])('does not delete when %s', async (_name, confirm, error, deletes, errors) => {
    const { fixture, calls, dialog, stepUp, navigate, toast } = await setup(Role.ADMIN);
    dialog.confirm.mockReturnValue(of(confirm));
    if (error) {
      stepUp.run.mockRejectedValue(error);
    }
    await (fixture.componentInstance as unknown as { remove(): Promise<void> }).remove();
    await settle(fixture);
    expect(calls.filter((c) => c.startsWith('delete'))).toHaveLength(deletes);
    expect(toast.error).toHaveBeenCalledTimes(errors);
    expect(navigate).not.toHaveBeenCalled();
  });

  it('ignores stale getCluster responses after route id changes', async () => {
    const { el, fixture } = await setup(Role.READONLY);
    let resolveFirst!: (v: GetK8sClusterResponse) => void;
    let resolveSecond!: (v: GetK8sClusterResponse) => void;
    const first = new Promise<GetK8sClusterResponse>((r) => (resolveFirst = r));
    const second = new Promise<GetK8sClusterResponse>((r) => (resolveSecond = r));
    const api = TestBed.inject(KubernetesApi);
    vi.spyOn(api, 'getCluster').mockImplementation((id) => (id === 'k2' ? first : second));

    fixture.componentRef.setInput('id', 'k2');
    fixture.detectChanges();
    fixture.componentRef.setInput('id', 'k3');
    fixture.detectChanges();

    resolveSecond(
      create(GetK8sClusterResponseSchema, {
        cluster: testK8sCluster({ id: 'k3', name: 'cluster-three' }),
      }),
    );
    await settle(fixture, 6);

    resolveFirst(
      create(GetK8sClusterResponseSchema, {
        cluster: testK8sCluster({ id: 'k2', name: 'stale-cluster-two' }),
      }),
    );
    await settle(fixture, 6);

    expect(text(el.querySelector('h1'))).toBe('cluster-three');
    expect(text(el)).not.toContain('stale-cluster-two');
  });

  it('ignores stale link completion after route id changes', async () => {
    const { fixture, toast } = await setup(Role.OPERATOR);
    let resolveLink!: (v: undefined) => void;
    const api = TestBed.inject(KubernetesApi);
    vi.spyOn(api, 'confirmNodeLink').mockReturnValue(new Promise((r) => (resolveLink = r)));

    const linking = (
      fixture.componentInstance as unknown as {
        link(row: {
          nodeName: string;
          suggestion: { serverId: string; serverName: string; role: string };
        }): Promise<void>;
      }
    ).link({
      nodeName: 'node-02',
      suggestion: { serverId: 'srv-2', serverName: 'web-02', role: 'worker' },
    });
    fixture.componentRef.setInput('id', 'k2');
    await settle(fixture, 4);
    resolveLink(undefined);
    await linking;

    expect(toast.success).not.toHaveBeenCalled();
  });
});
