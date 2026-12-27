import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { timestampDate, timestampFromDate } from '@bufbuild/protobuf/wkt';
import { createRouterTransport } from '@connectrpc/connect';
import {
  LogicalClusterService,
  MaintenanceService,
  RolloutSchema,
  RolloutStrategySchema,
  type CheckDriftRequest,
  type CreateClusterRequest,
  type DeleteClusterRequest,
  type DeleteConfigItemRequest,
  type ListClustersRequest,
  type PutConfigItemRequest,
  type ReconcileRequest,
  type SetMaintenanceRequest,
  type UpdateClusterRequest,
  type UpdateMemberRolesRequest,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { ClustersApi, MaintenanceApi } from './clusters-api';
import { testCluster, testDrift, testHealth, testItem, testMember } from './testing';

function setupClustersApi(
  handlers: Parameters<Parameters<typeof createRouterTransport>[0] extends (r: infer R) => unknown ? (r: R) => void : never> extends never
    ? never
    : Parameters<typeof createRouterTransport>[0],
) {
  const transport = createRouterTransport(handlers);
  TestBed.configureTestingModule({
    providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
  });
  return TestBed.inject(ClustersApi);
}

describe('ClustersApi', () => {
  it('lists clusters with optional serverId and returns response', async () => {
    const reqs: ListClustersRequest[] = [];
    const api = setupClustersApi((router) =>
      router.service(LogicalClusterService, {
        listClusters: (req) => {
          reqs.push(req);
          return {
            clusters: [testCluster()],
            types: [{ type: 'generic', configSchemaJson: '{}', capabilities: [] }],
          };
        },
      }),
    );

    const all = await api.listClusters();
    const filtered = await api.listClusters('srv-1');
    expect(reqs.map((r) => r.serverId)).toEqual(['', 'srv-1']);
    expect(all.clusters).toHaveLength(1);
    expect(filtered.types[0].type).toBe('generic');
  });

  it('gets a cluster and throws when cluster is missing', async () => {
    const api = setupClustersApi((router) =>
      router.service(LogicalClusterService, {
        getCluster: (req) =>
          req.clusterId === 'missing' ? { members: [] } : { cluster: testCluster(), members: [testMember()] },
      }),
    );

    const res = await api.getCluster('c1');
    expect(res.cluster?.id).toBe('c1');
    expect(res.members).toHaveLength(1);
    await expect(api.getCluster('missing')).rejects.toThrow('GetCluster returned no cluster for missing');
  });

  it('creates, updates, and deletes clusters with defaults and cloned member arrays', async () => {
    const created: CreateClusterRequest[] = [];
    const updated: UpdateClusterRequest[] = [];
    const deleted: DeleteClusterRequest[] = [];
    const api = setupClustersApi((router) =>
      router.service(LogicalClusterService, {
        createCluster: (req) => {
          created.push(req);
          return req.name === 'empty' ? {} : { cluster: testCluster({ name: req.name }) };
        },
        updateCluster: (req) => {
          updated.push(req);
          return req.name === 'empty' ? {} : { cluster: testCluster({ id: req.clusterId, name: req.name }) };
        },
        deleteCluster: (req) => {
          deleted.push(req);
          return {};
        },
      }),
    );

    const roles = ['web'];
    const c = await api.createCluster({
      name: 'web',
      description: 'Web tier',
      members: [{ serverId: 'srv-1', roles }],
    });
    roles.push('mutated');

    expect(c.name).toBe('web');
    expect(created[0]).toMatchObject({
      name: 'web',
      type: '',
      description: 'Web tier',
      configJson: '',
      members: [{ serverId: 'srv-1', roles: ['web'] }],
    });
    await expect(api.createCluster({ name: 'empty', description: '' })).rejects.toThrow(
      'CreateCluster returned no result',
    );

    const u = await api.updateCluster('c1', { name: 'web-2', description: 'Updated', configJson: '{}' });
    expect(u.id).toBe('c1');
    expect(updated[0]).toMatchObject({ clusterId: 'c1', name: 'web-2', description: 'Updated', configJson: '{}' });
    await expect(
      api.updateCluster('c1', { name: 'empty', description: '', configJson: '{}' }),
    ).rejects.toThrow('UpdateCluster returned no result');

    await api.deleteCluster('c1', 'web-2');
    expect(deleted[0]).toMatchObject({ clusterId: 'c1', confirmName: 'web-2' });
  });

  it('manages members and clones input arrays', async () => {
    const roleUpdates: UpdateMemberRolesRequest[] = [];
    const addedIds: string[][] = [];
    const removedIds: string[][] = [];
    const api = setupClustersApi((router) =>
      router.service(LogicalClusterService, {
        addMembers: (req) => {
          addedIds.push(req.members.map((m) => m.serverId));
          return { members: [testMember()] };
        },
        removeMembers: (req) => {
          removedIds.push([...req.serverIds]);
          return { members: [] };
        },
        updateMemberRoles: (req) => {
          roleUpdates.push(req);
          return req.serverId === 'srv-none' ? {} : { member: testMember({ roles: req.roles }) };
        },
      }),
    );

    const roles = ['db'];
    expect(await api.addMembers('c1', [{ serverId: 'srv-1', roles }])).toHaveLength(1);
    roles.push('cache');
    expect(addedIds).toEqual([['srv-1']]);

    expect(await api.removeMembers('c1', ['srv-1', 'srv-2'])).toEqual([]);
    expect(removedIds).toEqual([['srv-1', 'srv-2']]);

    const updated = await api.updateMemberRoles('c1', 'srv-1', ['web']);
    expect(updated?.roles).toEqual(['web']);
    expect(await api.updateMemberRoles('c1', 'srv-none', [])).toBeUndefined();
    expect(roleUpdates[0]).toMatchObject({ clusterId: 'c1', serverId: 'srv-1', roles: ['web'] });
  });

  it('fetches health and manages config items', async () => {
    const putReqs: PutConfigItemRequest[] = [];
    const delReqs: DeleteConfigItemRequest[] = [];
    const api = setupClustersApi((router) =>
      router.service(LogicalClusterService, {
        getClusterHealth: (req) => (req.clusterId === 'missing' ? {} : { health: testHealth() }),
        listConfigItems: () => ({ items: [testItem()], kinds: [{ kind: 'sysctl', description: 'k', schemaJson: '{}' }] }),
        putConfigItem: (req) => {
          putReqs.push(req);
          return req.name === 'empty' ? {} : { item: testItem({ name: req.name }) };
        },
        deleteConfigItem: (req) => {
          delReqs.push(req);
          return {};
        },
      }),
    );

    expect((await api.getClusterHealth('c1')).clusterId).toBe('c1');
    await expect(api.getClusterHealth('missing')).rejects.toThrow('GetClusterHealth returned no result');

    const list = await api.listConfigItems('c1');
    expect(list.items).toHaveLength(1);
    expect(list.kinds).toHaveLength(1);

    const saved = await api.putConfigItem({
      clusterId: 'c1',
      itemId: '',
      name: 'kernel',
      kind: 'sysctl',
      specJson: '{"values":{}}',
      roles: ['web'],
      expectedVersion: 0,
    });
    expect(saved.name).toBe('kernel');
    expect(putReqs[0].roles).toEqual(['web']);
    await expect(
      api.putConfigItem({
        clusterId: 'c1',
        itemId: '',
        name: 'empty',
        kind: 'sysctl',
        specJson: '{}',
        roles: [],
        expectedVersion: 0,
      }),
    ).rejects.toThrow('PutConfigItem returned no result');

    await api.deleteConfigItem('c1', 'i1');
    expect(delReqs[0]).toMatchObject({ clusterId: 'c1', itemId: 'i1' });
  });

  it('checks drift, fetches drift reports, and starts reconciles', async () => {
    const checkReqs: CheckDriftRequest[] = [];
    const reconcileReqs: ReconcileRequest[] = [];
    const api = setupClustersApi((router) =>
      router.service(LogicalClusterService, {
        checkDrift: (req) => {
          checkReqs.push(req);
          return { jobId: 'job-42' };
        },
        getDriftReport: () => ({ entries: [testDrift()], inSync: 1, outOfSync: 0, errors: 0, unchecked: 0 }),
        reconcile: (req) => {
          reconcileReqs.push(req);
          return req.clusterId === 'missing' ? {} : { rollout: create(RolloutSchema, { id: 'r1' }) };
        },
      }),
    );

    expect(await api.checkDrift('c1')).toBe('job-42');
    expect(await api.checkDrift('c1', ['i1'], ['srv-1'])).toBe('job-42');
    expect(checkReqs[0]).toMatchObject({ clusterId: 'c1', itemIds: [], serverIds: [] });
    expect(checkReqs[1]).toMatchObject({ clusterId: 'c1', itemIds: ['i1'], serverIds: ['srv-1'] });

    const report = await api.getDriftReport('c1');
    expect(report.entries).toHaveLength(1);
    expect(report.inSync).toBe(1);

    const strategy = create(RolloutStrategySchema, { batchSize: 2, maxFailures: 1, pauseBetweenSeconds: 10 });
    const rollout = await api.reconcile({
      clusterId: 'c1',
      itemIds: ['i1'],
      serverIds: ['srv-1'],
      strategy,
      onlyDrifted: true,
      includeMaintenance: false,
    });
    expect(rollout.id).toBe('r1');
    expect(reconcileReqs[0]).toMatchObject({
      clusterId: 'c1',
      itemIds: ['i1'],
      serverIds: ['srv-1'],
      onlyDrifted: true,
      includeMaintenance: false,
    });
    await expect(
      api.reconcile({
        clusterId: 'missing',
        itemIds: [],
        serverIds: [],
        strategy,
        onlyDrifted: false,
        includeMaintenance: true,
      }),
    ).rejects.toThrow('Reconcile returned no result');
  });
});

describe('MaintenanceApi', () => {
  it('lists, sets, and clears maintenance windows', async () => {
    const setReqs: SetMaintenanceRequest[] = [];
    const cleared: string[] = [];
    const until = new Date('2026-12-27T18:00:00Z');
    const transport = createRouterTransport((router) =>
      router.service(MaintenanceService, {
        listMaintenance: () => ({
          windows: [{ serverId: 'srv-1', until: timestampFromDate(until), reason: 'Kernel', setBy: 'ada' }],
        }),
        setMaintenance: (req) => {
          setReqs.push(req);
          return req.serverId === 'missing'
            ? {}
            : { window: { serverId: req.serverId, until: req.until, reason: req.reason, setBy: 'ada' } };
        },
        clearMaintenance: (req) => {
          cleared.push(req.serverId);
          return {};
        },
      }),
    );
    TestBed.configureTestingModule({
      providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
    });
    const api = TestBed.inject(MaintenanceApi);

    const list = await api.listMaintenance();
    expect(list).toHaveLength(1);
    expect(list[0].serverId).toBe('srv-1');

    const w = await api.setMaintenance('srv-1', until, 'RAID swap');
    expect(w.reason).toBe('RAID swap');
    expect(timestampDate(setReqs[0].until!)).toEqual(until);
    await expect(api.setMaintenance('missing', until, 'x')).rejects.toThrow(
      'SetMaintenance returned no result',
    );

    await api.clearMaintenance('srv-1');
    expect(cleared).toEqual(['srv-1']);
  });
});
