import { ConnectFailure, ConnectStream, type ConnectHandler } from './connect-mock';
import {
  kubernetesHandlers,
  newKubernetesCalls,
  type KubernetesMockOptions,
} from './kubernetes-mock';

/**
 * Mock data and handlers for the e2e tests of the Kubernetes resource
 * explorer (K8sResourceService), on top of the Kubernetes mock (auth,
 * servers, KubernetesService with cluster k1 "prod"). Messages are in the
 * proto3 JSON form (enums as names, 64-bit integers as strings).
 *
 * WatchResources answers like the API server: ADDED for every current
 * object, then SYNCED; the mocked stream ends afterwards, so the table
 * reconnects with backoff (the rows stay).
 */

const ALL_VERBS = ['get', 'list', 'watch', 'create', 'update', 'patch', 'delete'];
const created = '2026-12-07T08:00:00Z';

function apiResource(
  group: string,
  resource: string,
  kind: string,
  extra: Record<string, unknown> = {},
): Record<string, unknown> {
  return {
    group,
    version: 'v1',
    resource,
    kind,
    namespaced: true,
    verbs: ALL_VERBS,
    preferred: true,
    subresources: [],
    ...extra,
  };
}

const RESOURCES = [
  apiResource('', 'pods', 'Pod', { subresources: ['log', 'exec', 'status'], shortNames: ['po'] }),
  apiResource('', 'secrets', 'Secret'),
  apiResource('', 'configmaps', 'ConfigMap', { shortNames: ['cm'] }),
  apiResource('', 'namespaces', 'Namespace', { namespaced: false, shortNames: ['ns'] }),
  apiResource('apps', 'deployments', 'Deployment', {
    subresources: ['scale', 'status'],
    shortNames: ['deploy'],
  }),
  apiResource('networking.k8s.io', 'ingresses', 'Ingress', { shortNames: ['ing'] }),
  apiResource('cert-manager.io', 'certificates', 'Certificate', { shortNames: ['cert'] }),
];

interface MockObject {
  name: string;
  namespace: string;
  uid: string;
  cells: string[];
  object: Record<string, unknown>;
}

function pod(name: string, namespace: string, phase: string): MockObject {
  return {
    name,
    namespace,
    uid: `uid-${name}`,
    cells: [name, '1/1', phase, '0', '2h'],
    object: {
      apiVersion: 'v1',
      kind: 'Pod',
      metadata: {
        name,
        namespace,
        uid: `uid-${name}`,
        creationTimestamp: created,
        labels: { app: 'web' },
      },
      spec: { containers: [{ name: 'app' }, { name: 'sidecar' }] },
      status: { phase },
    },
  };
}

function deployment(name: string, namespace: string, replicas: number): MockObject {
  return {
    name,
    namespace,
    uid: `uid-${name}`,
    cells: [name, `${replicas}/${replicas}`, String(replicas), String(replicas), '5d'],
    object: {
      apiVersion: 'apps/v1',
      kind: 'Deployment',
      metadata: { name, namespace, uid: `uid-${name}`, creationTimestamp: created },
      spec: { replicas },
    },
  };
}

const COLUMNS: Record<
  string,
  { name: string; type: string; format?: string; priority?: number }[]
> = {
  pods: [
    { name: 'Name', type: 'string', format: 'name' },
    { name: 'Ready', type: 'string' },
    { name: 'Status', type: 'string' },
    { name: 'Restarts', type: 'string' },
    { name: 'Age', type: 'string' },
  ],
  deployments: [
    { name: 'Name', type: 'string', format: 'name' },
    { name: 'Ready', type: 'string' },
    { name: 'Up-to-date', type: 'integer' },
    { name: 'Available', type: 'integer' },
    { name: 'Age', type: 'string' },
  ],
  default: [
    { name: 'Name', type: 'string', format: 'name' },
    { name: 'Age', type: 'string' },
  ],
};

/** Requests the explorer handlers received, for assertions. */
export interface ExplorerCalls {
  lists: { resource: string; namespace: string; labelSelector: string }[];
  scales: Record<string, unknown>[];
  restarts: Record<string, unknown>[];
  deletes: Record<string, unknown>[];
  applies: Record<string, unknown>[];
  reveals: Record<string, unknown>[];
  logs: Record<string, unknown>[];
}

export function newExplorerCalls(): ExplorerCalls {
  return { lists: [], scales: [], restarts: [], deletes: [], applies: [], reveals: [], logs: [] };
}

interface Gvr {
  group?: string;
  version?: string;
  resource?: string;
}

export function k8sExplorerHandlers(
  calls: ExplorerCalls,
  opts: KubernetesMockOptions = {},
): Record<string, ConnectHandler> {
  const store: Record<string, MockObject[]> = {
    pods: [pod('web-7d9f-abc', 'default', 'Running'), pod('worker-0', 'jobs', 'Pending')],
    deployments: [deployment('web', 'default', 2)],
    secrets: [
      {
        name: 'db-credentials',
        namespace: 'default',
        uid: 'uid-db-credentials',
        cells: ['db-credentials', 'Opaque', '2', '3d'],
        object: {
          apiVersion: 'v1',
          kind: 'Secret',
          metadata: { name: 'db-credentials', namespace: 'default', uid: 'uid-db-credentials' },
          type: 'Opaque',
          data: { username: '********', password: '********' },
        },
      },
    ],
    namespaces: ['default', 'jobs', 'kube-system'].map((name) => ({
      name,
      namespace: '',
      uid: `uid-ns-${name}`,
      cells: [name, 'Active', '30d'],
      object: { apiVersion: 'v1', kind: 'Namespace', metadata: { name, uid: `uid-ns-${name}` } },
    })),
  };
  const items = (gvr: Gvr | undefined, namespace: string) =>
    (store[gvr?.resource ?? ''] ?? []).filter((o) => !namespace || o.namespace === namespace);
  const find = (gvr: Gvr | undefined, namespace: string, name: string) =>
    items(gvr, namespace).find((o) => o.name === name);
  const yaml = (o: MockObject) =>
    `apiVersion: ${o.object['apiVersion']}\nkind: ${o.object['kind']}\nmetadata:\n  name: ${o.name}\n` +
    (o.namespace ? `  namespace: ${o.namespace}\n` : '');

  return {
    ...kubernetesHandlers(newKubernetesCalls(), { requireFreshMfa: false, ...opts }),

    'K8sResourceService/ListAPIResources': () => ({ resources: RESOURCES, fetchedAt: created }),
    'K8sResourceService/ListResources': (body) => {
      const req = body as { gvr?: Gvr; namespace?: string; labelSelector?: string };
      const resource = req.gvr?.resource ?? '';
      calls.lists.push({
        resource,
        namespace: req.namespace ?? '',
        labelSelector: req.labelSelector ?? '',
      });
      return {
        columns: COLUMNS[resource] ?? COLUMNS['default'],
        items: items(req.gvr, req.namespace ?? '').map((o) => ({
          name: o.name,
          namespace: o.namespace,
          uid: o.uid,
          resourceVersion: '100',
          createdAt: created,
          cells: o.cells,
        })),
        resourceVersion: '100',
        masked: resource === 'secrets',
      };
    },
    'K8sResourceService/WatchResources': (body) => {
      const req = body as { gvr?: Gvr; namespace?: string };
      return new ConnectStream([
        ...items(req.gvr, req.namespace ?? '').map((o) => ({
          type: 'K8S_WATCH_EVENT_TYPE_ADDED',
          name: o.name,
          namespace: o.namespace,
          uid: o.uid,
          resourceVersion: '100',
          object: JSON.stringify(o.object),
        })),
        { type: 'K8S_WATCH_EVENT_TYPE_SYNCED' },
      ]);
    },
    'K8sResourceService/GetResource': (body) => {
      const req = body as { gvr?: Gvr; namespace?: string; name: string };
      const o = find(req.gvr, req.namespace ?? '', req.name);
      if (!o) {
        return new ConnectFailure('not_found', `${req.name} not found`, 404);
      }
      const secret = req.gvr?.resource === 'secrets';
      return {
        json: JSON.stringify(o.object),
        yaml: yaml(o),
        kind: String(o.object['kind']),
        resourceVersion: '100',
        masked: secret,
        secretKeys: secret ? ['password', 'username'] : [],
      };
    },
    'K8sResourceService/ListEvents': () => ({
      events: [
        {
          type: 'Warning',
          reason: 'BackOff',
          message: 'Back-off restarting failed container',
          count: 3,
          lastSeen: created,
          source: 'kubelet',
        },
      ],
    }),
    'K8sResourceService/ApplyResource': (body) => {
      const req = body as { yaml: string; dryRun?: boolean };
      calls.applies.push(req as unknown as Record<string, unknown>);
      return {
        dryRun: !!req.dryRun,
        results: [
          {
            group: 'apps',
            version: 'v1',
            resource: 'deployments',
            kind: 'Deployment',
            namespace: 'default',
            name: 'web',
            object: req.yaml,
          },
        ],
      };
    },
    'K8sResourceService/ScaleResource': (body) => {
      const req = body as { name: string; replicas?: number };
      calls.scales.push(req as unknown as Record<string, unknown>);
      return { replicas: req.replicas ?? 0 };
    },
    'K8sResourceService/RestartWorkload': (body) => {
      calls.restarts.push(body as Record<string, unknown>);
      return { restartedAt: new Date().toISOString() };
    },
    'K8sResourceService/DeleteResource': (body) => {
      const req = body as { gvr?: Gvr; namespace?: string; name: string };
      calls.deletes.push(req as unknown as Record<string, unknown>);
      const list = store[req.gvr?.resource ?? ''];
      if (list) {
        store[req.gvr?.resource ?? ''] = list.filter(
          (o) => !(o.name === req.name && o.namespace === (req.namespace ?? '')),
        );
      }
      return {};
    },
    'K8sResourceService/RevealSecret': (body) => {
      const req = body as { key: string };
      calls.reveals.push(req as unknown as Record<string, unknown>);
      return { value: req.key === 'password' ? 's3cr3t-pw' : 'app', isUtf8: true };
    },
    'K8sResourceService/GetPodLogs': (body) => {
      calls.logs.push(body as Record<string, unknown>);
      return new ConnectStream([
        { data: 'starting server\nlistening on :8080\n' },
        { data: 'ERROR connection refused\n' },
      ]);
    },
  };
}
