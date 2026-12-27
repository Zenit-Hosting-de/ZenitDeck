import { TestBed } from '@angular/core/testing';
import { createRouterTransport } from '@connectrpc/connect';
import {
  K8sAgentMode,
  KubernetesService,
} from '../../../gen/zenitdeck/api/v1/kubernetes_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { KubernetesApi } from './kubernetes-api';
import { testBinding, testK8sCluster, testMembership, testToken } from './testing';

describe('KubernetesApi', () => {
  const calls: Record<string, unknown>[] = [];
  let omitCluster = false;

  beforeEach(() => {
    calls.length = 0;
    omitCluster = false;
    const transport = createRouterTransport((router) =>
      router.service(KubernetesService, {
        listClusters: () => {
          calls.push({ op: 'listClusters' });
          return { clusters: [testK8sCluster()] };
        },
        getCluster: (req) => {
          calls.push({ op: 'getCluster', id: req.id });
          return omitCluster
            ? { memberships: [], unlinkedNodes: [], suggestions: [] }
            : {
                cluster: testK8sCluster({ id: req.id }),
                memberships: [testMembership()],
                unlinkedNodes: ['node-02'],
                suggestions: [],
              };
        },
        createImport: (req) => {
          calls.push({ op: 'createImport', name: req.name, mode: req.mode });
          return {
            cluster: testK8sCluster({ name: req.name, mode: req.mode }),
            token: 'zdi_tok',
            manifestUrl: 'https://deck.example.org/import/zdi_tok.yaml',
            kubectlCommand: 'kubectl apply -f https://deck.example.org/import/zdi_tok.yaml',
          };
        },
        deleteCluster: (req) => {
          calls.push({ op: 'deleteCluster', id: req.id, confirmName: req.confirmName });
          return { cleanupCommand: 'kubectl delete ns zenitdeck-system' };
        },
        createKubeconfig: (req) => {
          calls.push({
            op: 'createKubeconfig',
            clusterId: req.clusterId,
            ttlSeconds: req.ttlSeconds,
            name: req.name,
          });
          return { kubeconfig: 'apiVersion: v1\n', token: testToken({ name: req.name }) };
        },
        listKubeconfigTokens: (req) => {
          calls.push({
            op: 'listKubeconfigTokens',
            allUsers: req.allUsers,
            clusterId: req.clusterId,
            includeEnded: req.includeEnded,
          });
          return { tokens: [testToken()] };
        },
        revokeKubeconfigToken: (req) => {
          calls.push({ op: 'revokeKubeconfigToken', id: req.id });
          return {};
        },
        listRoleBindings: (req) => {
          calls.push({ op: 'listRoleBindings', clusterId: req.clusterId });
          return { bindings: [testBinding()], drift: [], managed: true };
        },
        setRoleBinding: (req) => {
          calls.push({
            op: 'setRoleBinding',
            clusterId: req.clusterId,
            namespace: req.namespace,
            subjectKind: req.subjectKind,
            subject: req.subject,
            clusterRole: req.clusterRole,
          });
          return { binding: testBinding({ clusterRole: req.clusterRole }), reconcileError: '' };
        },
        deleteRoleBinding: (req) => {
          calls.push({ op: 'deleteRoleBinding', id: req.id });
          return { reconcileError: 'agent offline' };
        },
        confirmNodeLink: (req) => {
          calls.push({
            op: 'confirmNodeLink',
            clusterId: req.clusterId,
            serverId: req.serverId,
            nodeName: req.nodeName,
            role: req.role,
          });
          return { membership: testMembership({ serverId: req.serverId, nodeName: req.nodeName }) };
        },
        unlinkNode: (req) => {
          calls.push({ op: 'unlinkNode', clusterId: req.clusterId, serverId: req.serverId });
          return {};
        },
      }),
    );
    TestBed.configureTestingModule({
      providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
    });
  });

  it('lists and fetches clusters, failing when getCluster omits cluster', async () => {
    const api = TestBed.inject(KubernetesApi);
    const list = await api.listClusters();
    expect(list.map((c) => c.id)).toEqual(['k1']);

    const res = await api.getCluster('k2');
    expect(res.cluster?.id).toBe('k2');
    expect(res.unlinkedNodes).toEqual(['node-02']);

    omitCluster = true;
    await expect(api.getCluster('k-missing')).rejects.toThrow(
      'GetCluster returned no cluster for k-missing',
    );
  });

  it('creates imports, deletes clusters and issues kubeconfigs', async () => {
    const api = TestBed.inject(KubernetesApi);
    const imp = await api.createImport('edge', K8sAgentMode.READONLY);
    expect(imp.token).toBe('zdi_tok');

    const cleanup = await api.deleteCluster('k1', 'prod');
    expect(cleanup).toBe('kubectl delete ns zenitdeck-system');

    const kc = await api.createKubeconfig('k1', 3600, 'Laptop');
    expect(kc.kubeconfig).toBe('apiVersion: v1\n');
    expect(kc.token?.name).toBe('Laptop');

    expect(calls).toEqual([
      { op: 'createImport', name: 'edge', mode: K8sAgentMode.READONLY },
      { op: 'deleteCluster', id: 'k1', confirmName: 'prod' },
      { op: 'createKubeconfig', clusterId: 'k1', ttlSeconds: 3600, name: 'Laptop' },
    ]);
  });

  it('lists tokens with defaults and explicit filters, and revokes tokens', async () => {
    const api = TestBed.inject(KubernetesApi);
    expect(await api.listTokens()).toHaveLength(1);
    expect(
      await api.listTokens({ allUsers: true, clusterId: 'k1', includeEnded: true }),
    ).toHaveLength(1);
    await api.revokeToken('t1');

    expect(calls).toEqual([
      { op: 'listKubeconfigTokens', allUsers: false, clusterId: '', includeEnded: false },
      { op: 'listKubeconfigTokens', allUsers: true, clusterId: 'k1', includeEnded: true },
      { op: 'revokeKubeconfigToken', id: 't1' },
    ]);
  });

  it('manages role bindings', async () => {
    const api = TestBed.inject(KubernetesApi);
    const listed = await api.listRoleBindings('k1');
    expect(listed.bindings).toHaveLength(1);

    const setRes = await api.setRoleBinding({
      clusterId: 'k1',
      namespace: 'web',
      subjectKind: 'user',
      subject: 'ada',
      clusterRole: 'edit',
    });
    expect(setRes.binding?.clusterRole).toBe('edit');

    expect(await api.deleteRoleBinding('b1')).toBe('agent offline');
    expect(calls).toEqual([
      { op: 'listRoleBindings', clusterId: 'k1' },
      {
        op: 'setRoleBinding',
        clusterId: 'k1',
        namespace: 'web',
        subjectKind: 'user',
        subject: 'ada',
        clusterRole: 'edit',
      },
      { op: 'deleteRoleBinding', id: 'b1' },
    ]);
  });

  it('links and unlinks nodes', async () => {
    const api = TestBed.inject(KubernetesApi);
    const m = await api.confirmNodeLink('k1', 'srv-2', 'node-02', 'worker');
    expect(m?.nodeName).toBe('node-02');
    await api.unlinkNode('k1', 'srv-2');

    expect(calls).toEqual([
      {
        op: 'confirmNodeLink',
        clusterId: 'k1',
        serverId: 'srv-2',
        nodeName: 'node-02',
        role: 'worker',
      },
      { op: 'unlinkNode', clusterId: 'k1', serverId: 'srv-2' },
    ]);
  });
});
