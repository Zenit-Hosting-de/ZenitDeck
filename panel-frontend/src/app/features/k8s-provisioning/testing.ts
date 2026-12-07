import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  ProvDistributionSchema,
  ProvPlanSchema,
  ProvPreflightCheckSchema,
  ProvPreflightReportSchema,
  ProvRunSchema,
  ProvRunStatus,
  ProvSnapshotSchema,
  ProvStepSchema,
  type ProvDistribution,
  type ProvPlan,
  type ProvPreflightCheck,
  type ProvPreflightReport,
  type ProvRun,
  type ProvSnapshot,
  type ProvStep,
} from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { K3S_SCHEMA, RKE2_SCHEMA } from './test-schemas';

type Fields<T> = Partial<Omit<T, '$typeName'>>;

/** k3s with two versions and the real configuration schema. */
export function testDistribution(overrides: Fields<ProvDistribution> = {}): ProvDistribution {
  return create(ProvDistributionSchema, {
    name: 'k3s',
    versions: ['v1.31.4+k3s1', 'v1.30.8+k3s1'],
    defaultVersion: 'v1.31.4+k3s1',
    configSchemaJson: K3S_SCHEMA,
    cnis: ['flannel', 'none'],
    ...overrides,
  });
}

/** RKE2 without versions (disabled). */
export function testRke2(overrides: Fields<ProvDistribution> = {}): ProvDistribution {
  return create(ProvDistributionSchema, {
    name: 'rke2',
    versions: [],
    configSchemaJson: RKE2_SCHEMA,
    ...overrides,
  });
}

export function testCheck(overrides: Fields<ProvPreflightCheck> = {}): ProvPreflightCheck {
  return create(ProvPreflightCheckSchema, {
    name: 'agent_online',
    ok: true,
    blocking: true,
    ...overrides,
  });
}

export function testReport(checks: ProvPreflightCheck[], ok?: boolean): ProvPreflightReport {
  return create(ProvPreflightReportSchema, {
    ok: ok ?? checks.every((c) => c.ok || !c.blocking),
    checks,
  });
}

export function testStep(index: number, overrides: Fields<ProvStep> = {}): ProvStep {
  return create(ProvStepSchema, {
    index,
    batch: 1,
    kind: 'agent',
    op: 'install',
    name: `step ${index}`,
    serverId: 'srv-1',
    ...overrides,
  });
}

/** A create plan with three batches. */
export function testPlan(overrides: Fields<ProvPlan> = {}): ProvPlan {
  return create(ProvPlanSchema, {
    runId: 'run-1',
    clusterId: 'cl-1',
    clusterName: 'prod',
    distribution: 'k3s',
    operation: 'create',
    summary: 'create k3s cluster prod with 2 nodes',
    warnings: [],
    destructive: false,
    batches: 3,
    steps: [
      testStep(0, { name: 'install control plane on cp-1', batch: 1, serverId: 'srv-1' }),
      testStep(1, {
        name: 'wait for cp-1',
        batch: 1,
        kind: 'wait_ready',
        op: '',
        serverId: 'srv-1',
      }),
      testStep(2, { name: 'install worker on w-1', batch: 2, serverId: 'srv-2' }),
      testStep(3, { name: 'finalize', batch: 3, kind: 'finalize', op: '', serverId: '' }),
    ],
    expiresAt: timestampFromDate(new Date('2026-12-07T12:30:00Z')),
    ...overrides,
  });
}

export function testRun(overrides: Fields<ProvRun> = {}): ProvRun {
  return create(ProvRunSchema, {
    plan: testPlan(),
    status: ProvRunStatus.RUNNING,
    jobId: '',
    currentBatch: 1,
    createdBy: 'ada',
    confirmedBy: 'ada',
    createdAt: timestampFromDate(new Date('2026-12-07T12:00:00Z')),
    ...overrides,
  });
}

export function testSnapshot(overrides: Fields<ProvSnapshot> = {}): ProvSnapshot {
  return create(ProvSnapshotSchema, {
    id: 'snap-1',
    clusterId: 'cl-1',
    name: 'etcd-snapshot-cp-1-1765000000',
    location: 'local://srv-1/etcd-snapshot-cp-1-1765000000',
    storage: 'local',
    serverId: 'srv-1',
    sizeBytes: 5n * 1024n * 1024n,
    kind: 'scheduled',
    createdBy: '',
    createdAt: timestampFromDate(new Date('2026-12-07T06:00:00Z')),
    ...overrides,
  });
}
