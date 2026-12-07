import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  K8sNodeItemSchema,
  K8sNodePodItemSchema,
  type K8sNodeItem,
  type K8sNodePodItem,
} from '../../../gen/zenitdeck/api/v1/k8snodes_pb';

/** Test data of the node management (unit tests only). */

export const ts = (iso: string) => timestampFromDate(new Date(iso));

export function testNode(overrides: MessageInitShape<typeof K8sNodeItemSchema> = {}): K8sNodeItem {
  return create(K8sNodeItemSchema, {
    name: 'node-01',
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
    hostname: 'node-01',
    conditions: [
      {
        type: 'Ready',
        status: 'True',
        reason: 'KubeletReady',
        message: 'kubelet is posting ready status',
        lastTransitionTime: ts('2026-12-07T10:00:00Z'),
      },
      { type: 'MemoryPressure', status: 'False', reason: 'KubeletHasSufficientMemory' },
      { type: 'DiskPressure', status: 'False', reason: 'KubeletHasNoDiskPressure' },
    ],
    taints: [],
    labels: {
      'kubernetes.io/hostname': 'node-01',
      'node-role.kubernetes.io/control-plane': 'true',
      env: 'prod',
    },
    capacity: { cpuCores: 4, memoryBytes: 8n * 1024n ** 3n, pods: 110n },
    allocatable: { cpuCores: 4, memoryBytes: 8n * 1024n ** 3n, pods: 110n },
    usage: { cpuCores: 1, memoryBytes: 2n * 1024n ** 3n, cpuPercent: 25, memoryPercent: 25 },
    server: {
      serverId: 'srv-1',
      serverName: 'web-01',
      role: 'control-plane',
      status: 'online',
      agentConnected: true,
    },
    createdAt: ts('2026-12-01T08:00:00Z'),
    podCidr: '10.42.0.0/24',
    podCount: 2,
    ...overrides,
  } as MessageInitShape<typeof K8sNodeItemSchema>);
}

export function testPod(
  overrides: MessageInitShape<typeof K8sNodePodItemSchema> = {},
): K8sNodePodItem {
  return create(K8sNodePodItemSchema, {
    namespace: 'default',
    name: 'web-6d4b-abcde',
    phase: 'Running',
    ready: true,
    restarts: 0,
    ownerKind: 'ReplicaSet',
    ownerName: 'web-6d4b',
    createdAt: ts('2026-12-07T09:00:00Z'),
    ...overrides,
  } as MessageInitShape<typeof K8sNodePodItemSchema>);
}
