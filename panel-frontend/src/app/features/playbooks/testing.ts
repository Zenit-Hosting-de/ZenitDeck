import { create } from '@bufbuild/protobuf';
import { createRouterTransport, type ConnectError } from '@connectrpc/connect';
import { LogicalClusterService, RolloutService, RolloutStatus } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import {
  PlaybookPlanSchema,
  PlaybookRunStatus,
  PlaybookSchema,
  PlaybookService,
  PlaybookStepStatus,
  type CreatePlaybookRequest,
  type PlanPlaybookRequest,
  type RunPlaybookRequest,
  type UpdatePlaybookRequest,
} from '../../../gen/zenitdeck/api/v1/playbooks_pb';
import { ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';

/** Definition JSON used by the tests (one parameter of each type). */
export const TEST_DEFINITION = JSON.stringify(
  {
    name: 'demo',
    title: 'Demo',
    destructive: true,
    parameters: [
      { name: 'port', label: 'Port', type: 'int', default: 22, min: 1, max: 65535, required: true },
      { name: 'unit', type: 'string', default: 'nginx.service', pattern: '[a-z.-]+' },
      { name: 'fw', type: 'bool', default: true },
      { name: 'mode', type: 'enum', options: ['a', 'b'], default: 'a' },
      { name: 'ntp', type: 'list', default: ['pool.ntp.org'], max_items: 2 },
    ],
    steps: [
      { id: 's1', name: 'Restart', kind: 'service', action: { unit: '${unit}', operation: 'restart' } },
    ],
  },
  null,
  2,
);

export function testPlaybook(fields: Partial<Record<string, unknown>> = {}) {
  return create(PlaybookSchema, {
    id: 'pb-1',
    name: 'demo',
    title: 'Demo',
    destructive: true,
    definitionJson: TEST_DEFINITION,
    stepCount: 1,
    actionKinds: ['service'],
    ...fields,
  });
}

export function testPlan() {
  return create(PlaybookPlanSchema, {
    id: 'plan-1',
    playbookId: 'pb-1',
    playbookName: 'demo',
    destructive: true,
    paramsJson: '{}',
    warnings: ['step fw: replaces the firewall'],
    servers: [
      {
        serverId: 'srv-1',
        serverName: 'web-1',
        osFamily: 'debian',
        steps: [{ stepId: 's1', name: 'Restart', kind: 'service', summary: 'restart nginx.service', actionJson: '{}' }],
      },
      {
        serverId: 'srv-2',
        serverName: 'web-2',
        skipped: true,
        skipReason: 'maintenance window',
        steps: [{ stepId: 's1', name: 'Restart', kind: 'service', skipped: true, skipReason: 'os_family is unknown' }],
      },
    ],
  });
}

/** Records the calls of the mocked PlaybookService. */
export interface PlaybookCalls {
  creates: CreatePlaybookRequest[];
  updates: UpdatePlaybookRequest[];
  deletes: string[];
  plans: PlanPlaybookRequest[];
  runs: RunPlaybookRequest[];
  /** Errors thrown by the next RunPlaybook calls (one per call, in order). */
  runErrors: ConnectError[];
}

export function newCalls(): PlaybookCalls {
  return { creates: [], updates: [], deletes: [], plans: [], runs: [], runErrors: [] };
}

/** A transport answering PlaybookService, ServerService, clusters and rollouts. */
export function playbooksTransport(calls: PlaybookCalls) {
  return createRouterTransport((router) => {
    router.service(PlaybookService, {
      listPlaybooks: () => ({
        playbooks: [
          testPlaybook(),
          testPlaybook({ id: 'pb-b', name: 'server-haerten', title: 'Server härten', builtin: true, destructive: false }),
        ],
        schemaJson: '{}',
      }),
      getPlaybook: (req) => ({
        playbook: req.id === 'pb-b' ? testPlaybook({ id: 'pb-b', builtin: true, destructive: false }) : testPlaybook(),
      }),
      createPlaybook: (req) => {
        calls.creates.push(req);
        return { playbook: testPlaybook({ id: 'pb-new' }) };
      },
      updatePlaybook: (req) => {
        calls.updates.push(req);
        return { playbook: testPlaybook() };
      },
      deletePlaybook: (req) => {
        calls.deletes.push(req.id);
        return {};
      },
      planPlaybook: (req) => {
        calls.plans.push(req);
        return { plan: testPlan() };
      },
      runPlaybook: (req) => {
        calls.runs.push(req);
        const err = calls.runErrors.shift();
        if (err) {
          throw err;
        }
        return { runId: 'plan-1', rolloutId: 'ro-1' };
      },
      listRuns: () => ({
        runs: [{ id: 'run-1', playbookName: 'demo', status: PlaybookRunStatus.SUCCEEDED, serverCount: 2, createdBy: 'alice' }],
      }),
      getRun: () => ({
        run: {
          id: 'run-1',
          playbookName: 'demo',
          status: PlaybookRunStatus.FAILED,
          paramsJson: '{"port":22}',
          rolloutId: 'ro-1',
          steps: [
            { serverId: 'srv-1', serverName: 'web-1', index: 0, stepId: 's1', name: 'Restart', kind: 'service', status: PlaybookStepStatus.SUCCEEDED },
            { serverId: 'srv-2', serverName: 'web-2', index: 0, stepId: 's1', name: 'Restart', kind: 'service', status: PlaybookStepStatus.FAILED, error: 'agent: unit not found' },
          ],
        },
      }),
    });
    router.service(ServerService, {
      listServers: () => ({ servers: [{ id: 'srv-1', name: 'web-1' }, { id: 'srv-2', name: 'web-2' }] }),
    });
    router.service(LogicalClusterService, {
      listClusters: () => ({ clusters: [{ id: 'cl-1', name: 'prod' }] }),
    });
    router.service(RolloutService, {
      getRollout: () => ({ rollout: { id: 'ro-1', status: RolloutStatus.RUNNING, stepsTotal: 2, stepsSucceeded: 1 } }),
      async *watchRollout() {
        yield { rollout: { id: 'ro-1', status: RolloutStatus.RUNNING, stepsTotal: 2, stepsSucceeded: 1 } };
        await new Promise(() => undefined);
      },
    });
  });
}
