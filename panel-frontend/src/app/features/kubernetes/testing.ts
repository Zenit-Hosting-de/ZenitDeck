import { create, type DescMessage, type MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  K8sAgentMode,
  K8sClusterSchema,
  K8sClusterStatus,
  K8sMembershipSchema,
  K8sRoleBindingSchema,
  KubeconfigTokenSchema,
  type K8sCluster,
  type K8sMembership,
  type K8sRoleBinding,
  type KubeconfigToken,
} from '../../../gen/zenitdeck/api/v1/kubernetes_pb';

/** Test data of the Kubernetes feature (unit tests only). */

function make<S extends DescMessage>(
  schema: S,
  defaults: MessageInitShape<S>,
  overrides: MessageInitShape<S>,
) {
  return create(schema, { ...defaults, ...overrides } as MessageInitShape<S>);
}

export const ts = (iso: string) => timestampFromDate(new Date(iso));

export function testK8sCluster(
  overrides: MessageInitShape<typeof K8sClusterSchema> = {},
): K8sCluster {
  return make(
    K8sClusterSchema,
    {
      id: 'k1',
      name: 'prod',
      origin: 'imported',
      distribution: 'k3s',
      version: 'v1.31.2+k3s1',
      mode: K8sAgentMode.FULL,
      status: K8sClusterStatus.ONLINE,
      nodeCount: 3,
      readyNodeCount: 3,
      apiServerReachable: true,
      agentConnected: true,
      agentVersion: '0.2.0',
      lastSeenAt: ts('2026-12-07T11:59:00Z'),
      createdAt: ts('2026-12-01T08:00:00Z'),
    },
    overrides,
  );
}

export function testMembership(
  overrides: MessageInitShape<typeof K8sMembershipSchema> = {},
): K8sMembership {
  return make(
    K8sMembershipSchema,
    {
      serverId: 'srv-1',
      serverName: 'node-01',
      nodeName: 'node-01',
      role: 'control-plane',
      joinedAt: ts('2026-12-02T08:00:00Z'),
    },
    overrides,
  );
}

export function testToken(
  overrides: MessageInitShape<typeof KubeconfigTokenSchema> = {},
): KubeconfigToken {
  return make(
    KubeconfigTokenSchema,
    {
      id: 't1',
      userId: 'u1',
      username: 'ada',
      clusterId: 'k1',
      clusterName: 'prod',
      name: 'Laptop',
      createdAt: ts('2026-12-07T08:00:00Z'),
      expiresAt: ts('2026-12-07T16:00:00Z'),
    },
    overrides,
  );
}

export function testBinding(
  overrides: MessageInitShape<typeof K8sRoleBindingSchema> = {},
): K8sRoleBinding {
  return make(
    K8sRoleBindingSchema,
    {
      id: 'b1',
      clusterId: 'k1',
      namespace: '',
      subjectKind: 'role',
      subject: 'operator',
      clusterRole: 'zenitdeck-operator',
      kubernetesSubject: 'zenitdeck:role:operator',
      isDefault: false,
      createdBy: 'ada',
    },
    overrides,
  );
}

/** The three built-in default bindings (ARCHITECTURE.md 5.4). */
export function defaultBindings(): K8sRoleBinding[] {
  return [
    testBinding({
      id: '',
      subject: 'admin',
      clusterRole: 'cluster-admin',
      kubernetesSubject: 'zenitdeck:role:admin',
      isDefault: true,
    }),
    testBinding({
      id: '',
      subject: 'operator',
      clusterRole: 'zenitdeck-operator',
      isDefault: true,
    }),
    testBinding({
      id: '',
      subject: 'readonly',
      clusterRole: 'view',
      kubernetesSubject: 'zenitdeck:role:readonly',
      isDefault: true,
    }),
  ];
}
