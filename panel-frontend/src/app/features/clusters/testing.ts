import { create, type DescMessage, type MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  ClusterHealthSchema,
  ClusterHealthState,
  ClusterMemberSchema,
  ConfigItemSchema,
  DriftEntrySchema,
  LogicalClusterSchema,
  MemberHealthSchema,
  type ClusterHealth,
  type ClusterMember,
  type ConfigItem,
  type DriftEntry,
  type LogicalCluster,
  type MemberHealth,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { ServerStatus } from '../../../gen/zenitdeck/api/v1/server_pb';

/** Creates a message from defaults and overrides (top-level fields replace the defaults). */
function make<S extends DescMessage>(
  schema: S,
  defaults: MessageInitShape<S>,
  overrides: MessageInitShape<S>,
) {
  return create(schema, { ...defaults, ...overrides } as MessageInitShape<S>);
}


/** A cluster for tests. */
export function testCluster(overrides: MessageInitShape<typeof LogicalClusterSchema> = {}): LogicalCluster {
  return make(LogicalClusterSchema, {
    id: 'c1',
    name: 'web',
    type: 'generic',
    description: 'Webserver',
    configJson: '{}',
    memberCount: 2,
    createdBy: 'ada',
    createdAt: timestampFromDate(new Date('2026-12-01T08:00:00Z')),
  }, overrides);
}

/** A member for tests. */
export function testMember(overrides: MessageInitShape<typeof ClusterMemberSchema> = {}): ClusterMember {
  return make(ClusterMemberSchema, {
    serverId: 'srv-1',
    serverName: 'web-01',
    roles: ['web'],
    status: ServerStatus.ONLINE,
    connected: true,
  }, overrides);
}

/** Health of one member for tests. */
export function testMemberHealth(overrides: MessageInitShape<typeof MemberHealthSchema> = {}): MemberHealth {
  return make(MemberHealthSchema, {
    serverId: 'srv-1',
    serverName: 'web-01',
    online: true,
    hasMetrics: true,
    cpuPercent: 12.5,
    memPercent: 40,
    diskPercent: 70,
    roles: ['web'],
  }, overrides);
}

/** Cluster health for tests: two members, one offline. */
export function testHealth(overrides: MessageInitShape<typeof ClusterHealthSchema> = {}): ClusterHealth {
  return make(ClusterHealthSchema, {
    clusterId: 'c1',
    state: ClusterHealthState.DEGRADED,
    membersTotal: 2,
    membersOnline: 1,
    membersOffline: 1,
    membersInMaintenance: 0,
    alertsFiring: 1,
    cpu: { avg: 12.5, max: 12.5, samples: 1 },
    memory: { avg: 40, max: 40, samples: 1 },
    disk: { avg: 70, max: 70, samples: 1 },
    driftInSync: 3,
    driftOutOfSync: 1,
    driftErrors: 0,
    driftCheckedAt: timestampFromDate(new Date('2026-12-07T11:00:00Z')),
    members: [
      testMemberHealth(),
      testMemberHealth({
        serverId: 'srv-2',
        serverName: 'web-02',
        online: false,
        hasMetrics: false,
        driftedItems: 1,
      }),
    ],
    reasons: ['1 member offline'],
  }, overrides);
}

/** A configuration item for tests. */
export function testItem(overrides: MessageInitShape<typeof ConfigItemSchema> = {}): ConfigItem {
  return make(ConfigItemSchema, {
    id: 'i1',
    clusterId: 'c1',
    name: 'kernel',
    kind: 'sysctl',
    specJson: '{"values":{"net.ipv4.ip_forward":"1","vm.swappiness":"10"}}',
    roles: [],
    version: 3,
    updatedBy: 'ada',
  }, overrides);
}

/** A drift entry for tests. */
export function testDrift(overrides: MessageInitShape<typeof DriftEntrySchema> = {}): DriftEntry {
  return make(DriftEntrySchema, {
    serverId: 'srv-1',
    serverName: 'web-01',
    itemId: 'i1',
    itemName: 'kernel',
    kind: 'sysctl',
    inSync: true,
    checkedAt: timestampFromDate(new Date('2026-12-07T11:00:00Z')),
  }, overrides);
}
