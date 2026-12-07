import { ConnectFailure, ConnectStream, type ConnectHandler } from './connect-mock';

/**
 * Mock data and handlers for the Kubernetes e2e tests (KubernetesService:
 * clusters, import, kubeconfig tokens, RBAC bindings, node links), on top of
 * the generic Connect mock in connect-mock.ts. Messages are in the proto3
 * JSON form (enums as names, 64-bit integers as strings). The handlers keep
 * state, so a created import, a revoked token or a new binding shows up in
 * the next list call.
 */

export const ADMIN = { id: 'u1', username: 'admin', displayName: 'Ada Admin', role: 'ROLE_ADMIN' };
export const READER = {
  id: 'u2',
  username: 'rita',
  displayName: 'Rita Read',
  role: 'ROLE_READONLY',
};

const iso = (offsetMs: number) => new Date(Date.now() + offsetMs).toISOString();

export const KUBECONFIG = [
  'apiVersion: v1',
  'kind: Config',
  'clusters:',
  '- name: prod',
  '  cluster:',
  '    server: https://deck.example.org/k8s/clusters/k1',
  'contexts:',
  '- name: prod',
  '  context: {cluster: prod, user: admin}',
  'current-context: prod',
  'users:',
  '- name: admin',
  '  user:',
  '    token: zdk_e2eSecretToken',
  '',
].join('\n');

const PROD = {
  id: 'k1',
  name: 'prod',
  origin: 'imported',
  distribution: 'k3s',
  version: 'v1.31.2+k3s1',
  mode: 'K8S_AGENT_MODE_FULL',
  status: 'K8S_CLUSTER_STATUS_ONLINE',
  nodeCount: 3,
  readyNodeCount: 3,
  apiServerReachable: true,
  agentConnected: true,
  agentVersion: '0.2.0',
  lastSeenAt: iso(0),
  createdAt: '2026-12-01T08:00:00Z',
};

const SERVERS = [
  { id: 'srv-1', name: 'node-01', status: 'SERVER_STATUS_ONLINE', labels: {} },
  { id: 'srv-2', name: 'node-02', status: 'SERVER_STATUS_ONLINE', labels: {} },
].map((s) => ({
  ...s,
  agentVersion: '0.1.0',
  lastSeenAt: iso(0),
  createdAt: '2026-12-01T08:00:00Z',
}));

/** Requests the handlers received, for assertions. */
export interface KubernetesCalls {
  imports: Record<string, unknown>[];
  kubeconfigs: Record<string, unknown>[];
  revoked: string[];
  bindings: Record<string, unknown>[];
  deletedBindings: string[];
  links: Record<string, unknown>[];
  deletes: Record<string, unknown>[];
  verifyTotp: number;
}

export function newKubernetesCalls(): KubernetesCalls {
  return {
    imports: [],
    kubeconfigs: [],
    revoked: [],
    bindings: [],
    deletedBindings: [],
    links: [],
    deletes: [],
    verifyTotp: 0,
  };
}

/** Options of {@link kubernetesHandlers}. */
export interface KubernetesMockOptions {
  /** The signed-in user (default {@link ADMIN}). */
  user?: typeof ADMIN;
  /** GetCluster polls of an import before its agent counts as connected (default 2). */
  pollsUntilConnected?: number;
  /** DeleteCluster first asks for a fresh second factor (default true). */
  requireFreshMfa?: boolean;
}

/** Handlers for auth, servers (for the server links) and the KubernetesService. */
export function kubernetesHandlers(
  calls: KubernetesCalls,
  opts: KubernetesMockOptions = {},
): Record<string, ConnectHandler> {
  const user = opts.user ?? ADMIN;
  const pollsUntilConnected = opts.pollsUntilConnected ?? 2;
  let signedIn = false;
  let freshMfa = !(opts.requireFreshMfa ?? true);
  let clusters: Record<string, unknown>[] = [PROD];
  let importPolls = 0;
  let memberships = [
    {
      serverId: 'srv-1',
      serverName: 'node-01',
      nodeName: 'node-01',
      role: 'control-plane',
      joinedAt: '2026-12-02T08:00:00Z',
    },
  ];
  let unlinked = ['node-02', 'node-03'];
  let tokens = [
    {
      id: 't1',
      userId: user.id,
      username: user.username,
      clusterId: 'k1',
      clusterName: 'prod',
      name: 'Laptop',
      createdAt: iso(-3_600_000),
      expiresAt: iso(7 * 3_600_000),
      lastUsedAt: iso(-600_000),
    },
  ];
  let bindings: Record<string, unknown>[] = [
    {
      clusterId: 'k1',
      subjectKind: 'role',
      subject: 'admin',
      clusterRole: 'cluster-admin',
      kubernetesSubject: 'zenitdeck:role:admin',
      isDefault: true,
    },
    {
      clusterId: 'k1',
      subjectKind: 'role',
      subject: 'operator',
      clusterRole: 'zenitdeck-operator',
      kubernetesSubject: 'zenitdeck:role:operator',
      isDefault: true,
    },
    {
      clusterId: 'k1',
      subjectKind: 'role',
      subject: 'readonly',
      clusterRole: 'view',
      kubernetesSubject: 'zenitdeck:role:readonly',
      isDefault: true,
    },
  ];
  const byId = (id: string) => clusters.find((c) => c['id'] === id);

  return {
    'AuthService/Me': () =>
      signedIn ? { user } : new ConnectFailure('unauthenticated', 'no session', 401),
    'AuthService/Login': () => ({ mfaRequired: true }),
    'AuthService/VerifyTotp': () => {
      if (signedIn) {
        calls.verifyTotp++;
        freshMfa = true;
      }
      signedIn = true;
      return { user };
    },
    'ServerService/ListServers': () => ({ servers: SERVERS }),
    'ServerService/GetServer': (body) => ({
      server: SERVERS.find((s) => s.id === (body as { id: string }).id) ?? SERVERS[0],
    }),
    'MetricsService/GetLatest': () => ({ latest: {} }),
    'MetricsService/QueryRange': () => ({ series: [] }),
    'MetricsService/WatchLatest': () => new ConnectStream([]),

    'KubernetesService/ListClusters': () => ({ clusters }),
    'KubernetesService/GetCluster': (body) => {
      const id = (body as { id: string }).id;
      let cluster = byId(id);
      if (!cluster) {
        return new ConnectFailure('not_found', 'cluster not found', 404);
      }
      if (
        cluster['status'] === 'K8S_CLUSTER_STATUS_PENDING' &&
        ++importPolls >= pollsUntilConnected
      ) {
        cluster = {
          ...cluster,
          status: 'K8S_CLUSTER_STATUS_ONLINE',
          agentConnected: true,
          version: 'v1.30.5+rke2r1',
          distribution: 'rke2',
          nodeCount: 2,
          readyNodeCount: 2,
          apiServerReachable: true,
          lastSeenAt: iso(0),
        };
        clusters = clusters.map((c) => (c['id'] === id ? cluster! : c));
      }
      if (id !== 'k1') {
        return { cluster, memberships: [], unlinkedNodes: [], suggestions: [] };
      }
      return {
        cluster,
        memberships,
        unlinkedNodes: unlinked,
        suggestions: unlinked.includes('node-02')
          ? [
              {
                nodeName: 'node-02',
                serverId: 'srv-2',
                serverName: 'node-02',
                matchedBy: 'machine_id',
                role: 'worker',
              },
            ]
          : [],
      };
    },
    'KubernetesService/CreateImport': (body) => {
      const req = body as { name: string; mode?: string };
      calls.imports.push(req as unknown as Record<string, unknown>);
      const cluster = {
        id: 'k2',
        name: req.name,
        origin: 'imported',
        mode: req.mode ?? 'K8S_AGENT_MODE_UNSPECIFIED',
        status: 'K8S_CLUSTER_STATUS_PENDING',
        createdAt: iso(0),
      };
      clusters = [...clusters, cluster];
      return {
        cluster,
        token: 'zdi_e2e',
        expiresAt: iso(3_600_000),
        manifestUrl: 'https://deck.example.org/import/zdi_e2e.yaml',
        kubectlCommand: 'kubectl apply -f https://deck.example.org/import/zdi_e2e.yaml',
      };
    },
    'KubernetesService/DeleteCluster': (body) => {
      if (!freshMfa) {
        return new ConnectFailure('permission_denied', 'fresh second factor required', 403);
      }
      calls.deletes.push(body as Record<string, unknown>);
      const id = (body as { id: string }).id;
      clusters = clusters.filter((c) => c['id'] !== id);
      return { cleanupCommand: 'kubectl delete namespace zenitdeck-system' };
    },
    'KubernetesService/CreateKubeconfig': (body) => {
      const req = body as { clusterId: string; ttlSeconds?: number; name?: string };
      calls.kubeconfigs.push(req as unknown as Record<string, unknown>);
      const token = {
        id: `t${tokens.length + 1}`,
        userId: user.id,
        username: user.username,
        clusterId: req.clusterId,
        clusterName: String(byId(req.clusterId)?.['name'] ?? ''),
        name: req.name ?? '',
        createdAt: iso(0),
        expiresAt: iso((req.ttlSeconds ?? 28_800) * 1000),
      };
      tokens = [...tokens, token];
      return { kubeconfig: KUBECONFIG, token };
    },
    'KubernetesService/ListKubeconfigTokens': (body) => {
      const req = body as { clusterId?: string; includeEnded?: boolean };
      return {
        tokens: tokens.filter(
          (t) =>
            (!req.clusterId || t.clusterId === req.clusterId) &&
            (req.includeEnded || !('revokedAt' in t)),
        ),
      };
    },
    'KubernetesService/RevokeKubeconfigToken': (body) => {
      const id = (body as { id: string }).id;
      calls.revoked.push(id);
      tokens = tokens.map((t) => (t.id === id ? { ...t, revokedAt: iso(0) } : t));
      return {};
    },
    'KubernetesService/ListRoleBindings': (body) => {
      const id = (body as { clusterId: string }).clusterId;
      return {
        bindings: bindings.filter((b) => b['clusterId'] === id),
        drift: [],
        managed: byId(id)?.['mode'] !== 'K8S_AGENT_MODE_READONLY',
      };
    },
    'KubernetesService/SetRoleBinding': (body) => {
      const req = body as Record<string, string>;
      calls.bindings.push(req);
      const binding = {
        ...req,
        id: `b${bindings.length + 1}`,
        kubernetesSubject: `zenitdeck:${req['subjectKind']}:${req['subject']}`,
        createdBy: user.username,
        createdAt: iso(0),
      };
      bindings = [...bindings, binding];
      return { binding };
    },
    'KubernetesService/DeleteRoleBinding': (body) => {
      const id = (body as { id: string }).id;
      calls.deletedBindings.push(id);
      bindings = bindings.filter((b) => b['id'] !== id);
      return {};
    },
    'KubernetesService/ConfirmNodeLink': (body) => {
      const req = body as { clusterId: string; serverId: string; nodeName: string; role: string };
      calls.links.push(req as unknown as Record<string, unknown>);
      const server = SERVERS.find((s) => s.id === req.serverId)!;
      const membership = {
        serverId: req.serverId,
        serverName: server.name,
        nodeName: req.nodeName,
        role: req.role,
        joinedAt: iso(0),
      };
      memberships = [...memberships, membership];
      unlinked = unlinked.filter((n) => n !== req.nodeName);
      return { membership };
    },
    'KubernetesService/UnlinkNode': (body) => {
      const req = body as { serverId: string };
      const m = memberships.find((x) => x.serverId === req.serverId);
      memberships = memberships.filter((x) => x.serverId !== req.serverId);
      if (m) {
        unlinked = [...unlinked, m.nodeName];
      }
      return {};
    },
  };
}
