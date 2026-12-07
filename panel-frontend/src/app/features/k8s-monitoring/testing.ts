import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  K8sClusterHealthSchema,
  K8sHealthState,
  K8sProblemSchema,
  type K8sClusterHealth,
  type K8sProblem,
} from '../../../gen/zenitdeck/api/v1/k8smonitoring_pb';

/** Test data of the Kubernetes monitoring (unit tests only). */

export const ts = (iso: string) => timestampFromDate(new Date(iso));

export function testHealth(
  overrides: MessageInitShape<typeof K8sClusterHealthSchema> = {},
): K8sClusterHealth {
  return create(K8sClusterHealthSchema, {
    clusterId: 'k1',
    clusterName: 'prod',
    state: K8sHealthState.WARNING,
    checkedAt: ts('2026-12-07T11:59:00Z'),
    agentConnected: true,
    apiServerReachable: true,
    kubernetesVersion: 'v1.31.2+k3s1',
    distribution: 'k3s',
    nodesTotal: 3,
    nodesReady: 2,
    podsTotal: 40,
    podsRunning: 36,
    podsPending: 2,
    podsFailing: 2,
    pvcsPending: 1,
    warningEventsPerMinute: 1.5,
    metricsAvailable: true,
    cpuUsageCores: 3,
    cpuAllocatableCores: 12,
    memoryUsageBytes: 8n * 1024n ** 3n,
    memoryAllocatableBytes: 32n * 1024n ** 3n,
    problemCounts: [
      { kind: 'pod_crashloop', count: 2 },
      { kind: 'node_not_ready', count: 1 },
    ],
    problemsTotal: 3,
    ...overrides,
  } as MessageInitShape<typeof K8sClusterHealthSchema>);
}

export function testProblem(overrides: MessageInitShape<typeof K8sProblemSchema> = {}): K8sProblem {
  return create(K8sProblemSchema, {
    kind: 'pod_crashloop',
    severity: 'warning',
    namespace: 'default',
    name: 'web-6d4b-abcde',
    node: 'node-02',
    reason: 'CrashLoopBackOff',
    message: 'back-off 5m0s restarting failed container',
    since: ts('2026-12-07T11:00:00Z'),
    value: 12,
    ...overrides,
  } as MessageInitShape<typeof K8sProblemSchema>);
}
