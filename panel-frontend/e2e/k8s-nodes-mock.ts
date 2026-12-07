import { ConnectStream, type ConnectHandler } from './connect-mock';
import {
  kubernetesHandlers,
  newKubernetesCalls,
  type KubernetesMockOptions,
} from './kubernetes-mock';

/**
 * Mock data and handlers for the e2e tests of the Kubernetes node management
 * (K8sNodeService) and monitoring (K8sMonitoringService), on top of the
 * Kubernetes mock (auth, servers, KubernetesService) and the generic Connect
 * mock. Messages are in the proto3 JSON form (enums as names, 64-bit
 * integers as strings). Cordon/uncordon change the state of the mock, so the
 * next ListNodes reflects them.
 */

const iso = (offsetMs: number) => new Date(Date.now() + offsetMs).toISOString();
const GIB = 1024 ** 3;

/** Requests the node and monitoring handlers received, for assertions. */
export interface NodeCalls {
  cordon: string[];
  uncordon: string[];
  drain: Record<string, unknown>[];
  labels: Record<string, unknown>[];
  taints: Record<string, unknown>[];
  watchHealth: number;
  queries: Record<string, unknown>[];
}

export function newNodeCalls(): NodeCalls {
  return {
    cordon: [],
    uncordon: [],
    drain: [],
    labels: [],
    taints: [],
    watchHealth: 0,
    queries: [],
  };
}

function node(name: string, overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    name,
    roles: ['control-plane'],
    ready: true,
    unschedulable: false,
    kubeletVersion: 'v1.31.2+k3s1',
    containerRuntimeVersion: 'containerd://1.7.22',
    osImage: 'Debian GNU/Linux 12 (bookworm)',
    kernelVersion: '6.1.0-26-amd64',
    architecture: 'amd64',
    operatingSystem: 'linux',
    internalIp: '10.0.0.11',
    hostname: name,
    conditions: [
      {
        type: 'Ready',
        status: 'True',
        reason: 'KubeletReady',
        message: 'kubelet is posting ready status',
        lastTransitionTime: iso(-3_600_000),
      },
      { type: 'DiskPressure', status: 'False', reason: 'KubeletHasNoDiskPressure' },
    ],
    taints: [],
    labels: { 'kubernetes.io/hostname': name, env: 'prod' },
    capacity: { cpuCores: 4, memoryBytes: String(8 * GIB), pods: '110' },
    allocatable: { cpuCores: 4, memoryBytes: String(8 * GIB), pods: '110' },
    usage: {
      cpuCores: 1,
      memoryBytes: String(2 * GIB),
      cpuPercent: 25,
      memoryPercent: 25,
      time: iso(0),
    },
    server: {
      serverId: 'srv-1',
      serverName: 'node-01',
      role: 'control-plane',
      status: 'online',
      agentConnected: true,
    },
    createdAt: '2026-12-01T08:00:00Z',
    podCidr: '10.42.0.0/24',
    podCount: 2,
    ...overrides,
  };
}

const PODS = [
  {
    namespace: 'default',
    name: 'web-6d4b-abcde',
    phase: 'Running',
    ready: true,
    restarts: 0,
    ownerKind: 'ReplicaSet',
    ownerName: 'web-6d4b',
    createdAt: iso(-7_200_000),
  },
  {
    namespace: 'default',
    name: 'api-7f9c-xyz12',
    phase: 'Running',
    reason: 'CrashLoopBackOff',
    ready: false,
    restarts: 12,
    ownerKind: 'ReplicaSet',
    ownerName: 'api-7f9c',
    createdAt: iso(-7_200_000),
  },
];

const HEALTH = {
  clusterId: 'k1',
  clusterName: 'prod',
  state: 'K8S_HEALTH_STATE_CRITICAL',
  checkedAt: iso(-30_000),
  agentConnected: true,
  apiServerReachable: true,
  kubernetesVersion: 'v1.31.2+k3s1',
  distribution: 'k3s',
  nodesTotal: 3,
  nodesReady: 2,
  nodesUnschedulable: 0,
  podsTotal: 40,
  podsRunning: 36,
  podsPending: 2,
  podsFailing: 2,
  pvcsPending: 1,
  warningEventsPerMinute: 1.5,
  metricsAvailable: true,
  cpuUsageCores: 3,
  cpuAllocatableCores: 12,
  memoryUsageBytes: String(8 * GIB),
  memoryAllocatableBytes: String(32 * GIB),
  certificates: [
    {
      source: 'configmap kube-system/kube-root-ca.crt ca.crt',
      subject: 'CN=k3s-server-ca',
      notAfter: iso(20 * 86_400_000),
      daysLeft: 20,
      isCa: true,
    },
  ],
  problemCounts: [
    { kind: 'node_not_ready', count: 1 },
    { kind: 'pod_crashloop', count: 1 },
    { kind: 'pvc_pending', count: 1 },
  ],
  problemsTotal: 3,
};

const PROBLEMS = [
  {
    kind: 'node_not_ready',
    severity: 'critical',
    name: 'node-03',
    reason: 'KubeletNotReady',
    message: 'container runtime is down',
    since: iso(-600_000),
  },
  {
    kind: 'pod_crashloop',
    severity: 'warning',
    namespace: 'default',
    name: 'api-7f9c-xyz12',
    node: 'node-01',
    reason: 'CrashLoopBackOff',
    message: 'back-off 5m0s restarting failed container',
    since: iso(-3_600_000),
    value: 12,
  },
  {
    kind: 'pvc_pending',
    severity: 'warning',
    namespace: 'default',
    name: 'data-db-0',
    reason: 'ProvisioningFailed',
    message: 'no storage class',
    since: iso(-1_800_000),
  },
];

function series(field: string, unit: string, base: number) {
  const points = Array.from({ length: 12 }, (_, i) => ({
    time: iso(-(55 - i * 5) * 60_000),
    value: base + (i % 3),
  }));
  return { field, object: '', unit, points };
}

/** Handlers for auth, servers, KubernetesService, K8sNodeService, K8sMonitoringService and the drain job. */
export function k8sNodeHandlers(
  calls: NodeCalls,
  opts: KubernetesMockOptions = {},
): Record<string, ConnectHandler> {
  const nodes: Record<string, Record<string, unknown>> = {
    'node-01': node('node-01'),
    'node-02': node('node-02', { roles: [], server: undefined, internalIp: '10.0.0.12' }),
    'node-03': node('node-03', {
      roles: [],
      ready: false,
      server: undefined,
      usage: undefined,
      conditions: [
        {
          type: 'Ready',
          status: 'False',
          reason: 'KubeletNotReady',
          message: 'container runtime is down',
        },
      ],
    }),
  };
  const update = (name: string, change: Record<string, unknown>) => {
    nodes[name] = { ...nodes[name], ...change };
    return { node: nodes[name] };
  };
  return {
    ...kubernetesHandlers(newKubernetesCalls(), opts),

    'K8sNodeService/ListNodes': () => ({ nodes: Object.values(nodes), metricsAvailable: true }),
    'K8sNodeService/GetNode': (body) => {
      const name = (body as { name: string }).name;
      return { node: nodes[name], pods: name === 'node-01' ? PODS : [] };
    },
    'K8sNodeService/CordonNode': (body) => {
      const name = (body as { name: string }).name;
      calls.cordon.push(name);
      return update(name, { unschedulable: true });
    },
    'K8sNodeService/UncordonNode': (body) => {
      const name = (body as { name: string }).name;
      calls.uncordon.push(name);
      return update(name, { unschedulable: false });
    },
    'K8sNodeService/DrainNode': (body) => {
      calls.drain.push(body as Record<string, unknown>);
      update((body as { name: string }).name, { unschedulable: true });
      return { jobId: 'job-drain-1' };
    },
    'K8sNodeService/SetNodeLabels': (body) => {
      const req = body as { name: string; set?: Record<string, string>; remove?: string[] };
      calls.labels.push(req as Record<string, unknown>);
      const labels = {
        ...(nodes[req.name]['labels'] as Record<string, string>),
        ...(req.set ?? {}),
      };
      for (const key of req.remove ?? []) {
        delete labels[key];
      }
      return update(req.name, { labels });
    },
    'K8sNodeService/SetNodeTaints': (body) => {
      const req = body as { name: string; taints?: unknown[] };
      calls.taints.push(req as Record<string, unknown>);
      return update(req.name, { taints: req.taints ?? [] });
    },

    'UpdateService/GetJob': (body) => ({
      job: {
        id: (body as { jobId: string }).jobId,
        kind: 'k8s.node_drain',
        state: 'JOB_STATE_RUNNING',
        targetKind: 'k8s_node',
        targetId: 'node-01',
        createdBy: 'admin',
        createdAt: iso(0),
        percent: -1,
      },
    }),
    'UpdateService/WatchJob': (body) => {
      const jobId = (body as { jobId: string }).jobId;
      return new ConnectStream([
        { jobId, seq: '1', time: iso(0), kind: 'JOB_EVENT_KIND_STATE', state: 'JOB_STATE_RUNNING' },
        {
          jobId,
          seq: '2',
          time: iso(0),
          kind: 'JOB_EVENT_KIND_LOG',
          message: 'evicting pod default/web-6d4b-abcde',
        },
        {
          jobId,
          seq: '3',
          time: iso(0),
          kind: 'JOB_EVENT_KIND_STATE',
          state: 'JOB_STATE_SUCCEEDED',
          resultJson: '{}',
        },
      ]);
    },

    'K8sMonitoringService/GetClusterHealth': () => ({ health: HEALTH }),
    'K8sMonitoringService/WatchClusterHealth': () => {
      calls.watchHealth++;
      return new ConnectStream([{ health: HEALTH }]);
    },
    'K8sMonitoringService/ListProblems': () => ({
      problems: PROBLEMS,
      checkedAt: HEALTH.checkedAt,
    }),
    'K8sMonitoringService/QueryClusterMetrics': (body) => {
      calls.queries.push(body as Record<string, unknown>);
      return {
        series: [
          series('cpu_percent', 'percent', 25),
          series('memory_percent', 'percent', 40),
          series('pods_running', 'count', 36),
          series('pods_failing', 'count', 2),
          series('nodes_ready', 'count', 2),
          series('warning_events_per_minute', 'per_minute', 1),
        ],
        stepSeconds: 300,
      };
    },
  };
}
