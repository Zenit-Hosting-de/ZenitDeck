import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  RolloutSchema,
  RolloutStatus,
  RolloutStepSchema,
  RolloutStepStatus,
  type Rollout,
  type RolloutStep,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';

type Fields<T> = Partial<Omit<T, '$typeName'>>;

/** A rollout step for tests. */
export function testStep(overrides: Fields<RolloutStep> = {}): RolloutStep {
  return create(RolloutStepSchema, {
    id: 'step-1',
    index: 0,
    batch: 0,
    serverId: 'srv-1',
    serverName: 'web-01',
    status: RolloutStepStatus.SUCCEEDED,
    message: 'applied 2 items',
    startedAt: timestampFromDate(new Date('2026-12-07T12:00:00Z')),
    finishedAt: timestampFromDate(new Date('2026-12-07T12:01:30Z')),
    health: { healthy: true, reasons: [] },
    ...overrides,
  });
}

/** A reconcile rollout of cluster "c1" with two batches for tests. */
export function testRollout(overrides: Fields<Rollout> = {}): Rollout {
  return create(RolloutSchema, {
    id: 'ro-1',
    name: 'web angleichen',
    kind: 'cluster.reconcile',
    status: RolloutStatus.RUNNING,
    clusterId: 'c1',
    target: { target: { case: 'cluster', value: { clusterId: 'c1', roles: [] } } },
    action: { action: { case: 'reconcile', value: { clusterId: 'c1', itemIds: [] } } },
    strategy: {
      batchSize: 1,
      maxFailures: 0,
      pauseBetweenSeconds: 30,
      healthCheck: { requireOnline: true, unitsActive: [], waitSeconds: 60 },
    },
    currentBatch: 1,
    totalBatches: 2,
    stepsTotal: 2,
    stepsSucceeded: 1,
    createdBy: 'ada',
    createdAt: timestampFromDate(new Date('2026-12-07T11:59:00Z')),
    startedAt: timestampFromDate(new Date('2026-12-07T12:00:00Z')),
    batches: [
      { index: 0, steps: [testStep()] },
      {
        index: 1,
        steps: [
          testStep({
            id: 'step-2',
            index: 1,
            batch: 1,
            serverId: 'srv-2',
            serverName: 'web-02',
            status: RolloutStepStatus.RUNNING,
            message: 'applying sysctl',
            finishedAt: undefined,
            health: undefined,
          }),
        ],
      },
    ],
    ...overrides,
  });
}
