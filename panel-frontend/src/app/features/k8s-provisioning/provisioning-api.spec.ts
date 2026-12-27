import { TestBed } from '@angular/core/testing';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { createRouterTransport } from '@connectrpc/connect';
import {
  ProvisioningService,
  ProvNodeRole,
  type GetProvisioningRunRequest,
  type ListProvisioningRunsRequest,
  type ProvCreateClusterRequest,
  type ProvCreateSnapshotRequest,
  type ProvJoinNodesRequest,
  type ProvListSnapshotsRequest,
  type ProvPlanCreateClusterRequest,
  type ProvPlanJoinRequest,
  type ProvPlanRemoveRequest,
  type ProvPlanUpgradeRequest,
  type ProvPreflightClusterRequest,
  type ProvRemoveNodesRequest,
  type ProvRestoreSnapshotRequest,
  type ProvUpgradeClusterRequest,
} from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { ProvisioningApi, toProvRole } from './provisioning-api';
import { testDistribution, testPlan, testReport, testRun, testSnapshot } from './testing';

interface StubOptions {
  omitPlan?: boolean;
  omitRun?: boolean;
}

function setup(options: StubOptions = {}) {
  const captured = {
    preflight: undefined as ProvPreflightClusterRequest | undefined,
    planCreate: undefined as ProvPlanCreateClusterRequest | undefined,
    create: undefined as ProvCreateClusterRequest | undefined,
    planJoin: undefined as ProvPlanJoinRequest | undefined,
    join: undefined as ProvJoinNodesRequest | undefined,
    planRemove: undefined as ProvPlanRemoveRequest | undefined,
    remove: undefined as ProvRemoveNodesRequest | undefined,
    planUpgrade: undefined as ProvPlanUpgradeRequest | undefined,
    upgrade: undefined as ProvUpgradeClusterRequest | undefined,
    listSnapshots: undefined as ProvListSnapshotsRequest | undefined,
    createSnapshot: undefined as ProvCreateSnapshotRequest | undefined,
    restore: undefined as ProvRestoreSnapshotRequest | undefined,
    getRun: undefined as GetProvisioningRunRequest | undefined,
    listRuns: undefined as ListProvisioningRunsRequest | undefined,
  };
  const syncedAt = timestampFromDate(new Date('2026-12-07T12:15:00Z'));
  const transport = createRouterTransport((router) =>
    router.service(ProvisioningService, {
      getDistributions: () => ({ distributions: [testDistribution()] }),
      preflightCluster: (req) => {
        captured.preflight = req;
        return { report: testReport([]) };
      },
      planCreateCluster: (req) => {
        captured.planCreate = req;
        return {
          plan: options.omitPlan ? undefined : testPlan(),
          report: testReport([]),
        };
      },
      createCluster: (req) => {
        captured.create = req;
        return { run: options.omitRun ? undefined : testRun() };
      },
      planJoin: (req) => {
        captured.planJoin = req;
        return {
          plan: options.omitPlan ? undefined : testPlan({ operation: 'join' }),
          report: testReport([]),
        };
      },
      joinNodes: (req) => {
        captured.join = req;
        return { run: options.omitRun ? undefined : testRun() };
      },
      planRemove: (req) => {
        captured.planRemove = req;
        return { plan: options.omitPlan ? undefined : testPlan({ operation: 'remove' }) };
      },
      removeNodes: (req) => {
        captured.remove = req;
        return { run: options.omitRun ? undefined : testRun() };
      },
      planUpgrade: (req) => {
        captured.planUpgrade = req;
        return { plan: options.omitPlan ? undefined : testPlan({ operation: 'upgrade' }) };
      },
      upgradeCluster: (req) => {
        captured.upgrade = req;
        return { run: options.omitRun ? undefined : testRun() };
      },
      listSnapshots: (req) => {
        captured.listSnapshots = req;
        return { snapshots: [testSnapshot()], syncedAt };
      },
      createSnapshot: (req) => {
        captured.createSnapshot = req;
        return { run: options.omitRun ? undefined : testRun() };
      },
      restoreSnapshot: (req) => {
        captured.restore = req;
        return req.planOnly
          ? { plan: options.omitPlan ? undefined : testPlan({ operation: 'restore' }) }
          : { run: options.omitRun ? undefined : testRun() };
      },
      getProvisioningRun: (req) => {
        captured.getRun = req;
        return { run: options.omitRun ? undefined : testRun() };
      },
      listProvisioningRuns: (req) => {
        captured.listRuns = req;
        return { runs: [testRun()] };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
  });
  return { api: TestBed.inject(ProvisioningApi), captured, syncedAt };
}

describe('ProvisioningApi', () => {
  it('maps wizard roles to proto roles', () => {
    expect(toProvRole('control-plane')).toBe(ProvNodeRole.CONTROL_PLANE);
    expect(toProvRole('worker')).toBe(ProvNodeRole.WORKER);
  });

  it('loads distributions and runs preflight with serialized config', async () => {
    const { api, captured } = setup();
    const dists = await api.getDistributions();
    expect(dists.map((d) => d.name)).toEqual(['k3s']);

    const report = await api.preflight('k3s', { version: 'v1.31.4+k3s1' }, [
      { serverId: 'srv-1', role: 'control-plane' },
      { serverId: 'srv-2', role: 'worker' },
    ]);
    expect(report?.ok).toBe(true);
    expect(captured.preflight?.distribution).toBe('k3s');
    expect(JSON.parse(captured.preflight?.configJson ?? '{}')).toEqual({
      version: 'v1.31.4+k3s1',
    });
    expect(captured.preflight?.members.map((m) => [m.serverId, m.role])).toEqual([
      ['srv-1', ProvNodeRole.CONTROL_PLANE],
      ['srv-2', ProvNodeRole.WORKER],
    ]);
  });

  it('plans and confirms cluster creation with optional S3 credentials', async () => {
    const { api, captured } = setup();
    const withS3 = await api.planCreate({
      name: 'prod',
      distribution: 'k3s',
      config: { version: 'v1.31.4+k3s1' },
      members: [{ serverId: 'srv-1', role: 'control-plane' }],
      s3: { accessKey: 'ak', secretKey: 'sk' },
    });
    expect(withS3.plan.runId).toBe('run-1');
    expect(withS3.report?.ok).toBe(true);
    expect(captured.planCreate?.s3Credentials).toMatchObject({ accessKey: 'ak', secretKey: 'sk' });

    await api.planCreate({
      name: 'prod',
      distribution: 'k3s',
      config: {},
      members: [{ serverId: 'srv-1', role: 'control-plane' }],
    });
    expect(captured.planCreate?.s3Credentials).toBeUndefined();

    const run = await api.createCluster('run-1');
    expect(run.plan?.runId).toBe('run-1');
    expect(captured.create).toMatchObject({ runId: 'run-1', confirm: true });
  });

  it('plans and confirms join, remove, and upgrade operations', async () => {
    const { api, captured } = setup();

    const joinPlan = await api.planJoin('cl-1', [{ serverId: 'srv-2', role: 'worker' }]);
    expect(joinPlan.plan.operation).toBe('join');
    expect(captured.planJoin?.members[0]).toMatchObject({
      serverId: 'srv-2',
      role: ProvNodeRole.WORKER,
    });
    await api.joinNodes('run-j');
    expect(captured.join).toMatchObject({ runId: 'run-j', confirm: true });

    const serverIds = ['srv-2'];
    const removePlan = await api.planRemove('cl-1', serverIds);
    expect(removePlan.operation).toBe('remove');
    expect(captured.planRemove).toMatchObject({ clusterId: 'cl-1', serverIds: ['srv-2'] });
    await api.removeNodes('run-r', 'prod');
    expect(captured.remove).toMatchObject({ runId: 'run-r', confirm: true, confirmName: 'prod' });

    const strategy = {
      batchSize: 2,
      maxFailures: 1,
      pauseBetweenSeconds: 15,
      healthWaitSeconds: 60,
    };
    const upgradePlan = await api.planUpgrade('cl-1', 'v1.31.4+k3s1', strategy);
    expect(upgradePlan.operation).toBe('upgrade');
    expect(captured.planUpgrade).toMatchObject({
      clusterId: 'cl-1',
      targetVersion: 'v1.31.4+k3s1',
      strategy,
    });
    await api.upgradeCluster('run-u');
    expect(captured.upgrade).toMatchObject({ runId: 'run-u', confirm: true });
  });

  it('lists, creates, plans restore, restores snapshots, and reads runs', async () => {
    const { api, captured, syncedAt } = setup();

    const snaps = await api.listSnapshots('cl-1');
    expect(captured.listSnapshots).toMatchObject({ clusterId: 'cl-1', limit: 0 });
    expect(snaps.snapshots).toHaveLength(1);
    expect(snaps.syncedAt?.seconds).toBe(syncedAt.seconds);

    await api.listSnapshots('cl-1', 10);
    expect(captured.listSnapshots?.limit).toBe(10);

    await api.createSnapshot('cl-1', 's3');
    expect(captured.createSnapshot).toMatchObject({ clusterId: 'cl-1', storage: 's3' });

    const restorePlan = await api.planRestore('cl-1', 'snap-1');
    expect(restorePlan.operation).toBe('restore');
    expect(captured.restore).toMatchObject({
      clusterId: 'cl-1',
      snapshotId: 'snap-1',
      planOnly: true,
    });

    await api.restoreSnapshot('cl-1', 'snap-1', 'run-rs', 'prod');
    expect(captured.restore).toMatchObject({
      clusterId: 'cl-1',
      snapshotId: 'snap-1',
      runId: 'run-rs',
      confirm: true,
      confirmName: 'prod',
    });

    await api.getRun('run-1');
    expect(captured.getRun?.runId).toBe('run-1');

    const runs = await api.listRuns('cl-1', 5);
    expect(runs).toHaveLength(1);
    expect(captured.listRuns).toMatchObject({ clusterId: 'cl-1', limit: 5 });
  });

  it('throws clear errors when the panel omits a required plan', async () => {
    const { api } = setup({ omitPlan: true });
    await expect(
      api.planCreate({ name: 'p', distribution: 'k3s', config: {}, members: [] }),
    ).rejects.toThrow('PlanCreateCluster returned no plan');
    await expect(api.planJoin('cl-1', [])).rejects.toThrow('PlanJoin returned no plan');
    await expect(api.planRemove('cl-1', [])).rejects.toThrow('PlanRemove returned no plan');
    await expect(
      api.planUpgrade('cl-1', 'v1.31.4+k3s1', {
        batchSize: 1,
        maxFailures: 0,
        pauseBetweenSeconds: 0,
        healthWaitSeconds: 0,
      }),
    ).rejects.toThrow('PlanUpgrade returned no plan');
    await expect(api.planRestore('cl-1', 'snap-1')).rejects.toThrow(
      'RestoreSnapshot returned no plan',
    );
  });

  it('throws clear errors when the panel omits a required run', async () => {
    const { api } = setup({ omitRun: true });
    await expect(api.createCluster('r')).rejects.toThrow('CreateCluster returned no run');
    await expect(api.joinNodes('r')).rejects.toThrow('JoinNodes returned no run');
    await expect(api.removeNodes('r', 'prod')).rejects.toThrow('RemoveNodes returned no run');
    await expect(api.upgradeCluster('r')).rejects.toThrow('UpgradeCluster returned no run');
    await expect(api.createSnapshot('cl-1', 'local')).rejects.toThrow(
      'CreateSnapshot returned no run',
    );
    await expect(api.restoreSnapshot('cl-1', 's', 'r', 'prod')).rejects.toThrow(
      'RestoreSnapshot returned no run',
    );
    await expect(api.getRun('r')).rejects.toThrow('GetProvisioningRun returned no run');
  });
});
