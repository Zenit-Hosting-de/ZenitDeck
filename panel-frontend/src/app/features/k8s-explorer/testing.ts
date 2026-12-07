import { create, type MessageInitShape } from '@bufbuild/protobuf';
import {
  K8sAPIResourceSchema,
  type K8sAPIResource,
} from '../../../gen/zenitdeck/api/v1/k8sresources_pb';

/** Test data of the resource explorer (unit tests only). */

export function apiResource(
  overrides: MessageInitShape<typeof K8sAPIResourceSchema> = {},
): K8sAPIResource {
  return create(K8sAPIResourceSchema, {
    group: '',
    version: 'v1',
    resource: 'pods',
    kind: 'Pod',
    namespaced: true,
    verbs: ['get', 'list', 'watch', 'create', 'update', 'patch', 'delete'],
    preferred: true,
    subresources: ['log', 'exec', 'status'],
    ...overrides,
  } as MessageInitShape<typeof K8sAPIResourceSchema>);
}

/** A typical discovery result: core, apps, networking, a CRD and noise. */
export function discovery(): K8sAPIResource[] {
  return [
    apiResource(),
    apiResource({ resource: 'secrets', kind: 'Secret', subresources: [] }),
    apiResource({ resource: 'configmaps', kind: 'ConfigMap', subresources: [] }),
    apiResource({ resource: 'namespaces', kind: 'Namespace', namespaced: false }),
    apiResource({ resource: 'bindings', kind: 'Binding', verbs: ['create'] }),
    apiResource({ resource: 'pods/log', kind: 'Pod' }),
    apiResource({
      group: 'apps',
      resource: 'deployments',
      kind: 'Deployment',
      subresources: ['scale', 'status'],
    }),
    apiResource({
      group: 'apps',
      version: 'v1beta1',
      resource: 'deployments',
      kind: 'Deployment',
      preferred: false,
    }),
    apiResource({
      group: 'networking.k8s.io',
      resource: 'ingresses',
      kind: 'Ingress',
      subresources: ['status'],
    }),
    apiResource({
      group: 'coordination.k8s.io',
      resource: 'leases',
      kind: 'Lease',
      subresources: [],
    }),
    apiResource({
      group: 'cert-manager.io',
      resource: 'certificates',
      kind: 'Certificate',
      shortNames: ['cert'],
      subresources: ['status'],
    }),
  ];
}

/** A pod object as JSON. */
export function podJson(name = 'web-1', namespace = 'default'): string {
  return JSON.stringify({
    apiVersion: 'v1',
    kind: 'Pod',
    metadata: {
      name,
      namespace,
      uid: `uid-${name}`,
      creationTimestamp: '2026-12-07T10:00:00Z',
      labels: { app: 'web', tier: 'frontend' },
      ownerReferences: [{ kind: 'ReplicaSet', name: 'web-6d4b' }],
    },
    spec: {
      containers: [{ name: 'app' }, { name: 'sidecar' }],
      initContainers: [{ name: 'init' }],
    },
    status: { phase: 'Running' },
  });
}
