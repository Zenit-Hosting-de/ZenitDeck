import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  PluginHealthState,
  PluginPlanSchema,
  PluginStatusSchema,
  type PluginPlan,
  type PluginStatus,
} from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';

/** Test data of the cluster plugin views (unit tests only). */

const observedAt = timestampFromDate(new Date('2026-12-07T10:00:00Z'));

function base(
  type: string,
  overrides: MessageInitShape<typeof PluginStatusSchema>,
): PluginStatus {
  return create(PluginStatusSchema, {
    clusterId: 'c1',
    clusterName: 'prod-' + type,
    clusterType: type,
    state: PluginHealthState.HEALTHY,
    observedAt,
    members: [
      { serverId: 'srv-1', serverName: 'node-01', healthy: true },
      { serverId: 'srv-2', serverName: 'node-02', healthy: true },
      { serverId: 'srv-3', serverName: 'node-03', healthy: true },
    ],
    ...overrides,
  } as MessageInitShape<typeof PluginStatusSchema>);
}

export function pveStatus(overrides: MessageInitShape<typeof PluginStatusSchema> = {}): PluginStatus {
  return base('proxmox', {
    detail: {
      case: 'pve',
      value: {
        clusterName: 'pve',
        quorate: true,
        expectedVotes: 3,
        totalVotes: 2,
        quorum: 2,
        toleratedFailures: 0,
        sourceServerId: 'srv-1',
        nodes: [
          { name: 'pve1', nodeId: 1, online: true, ip: '10.0.0.1', votes: 1, serverId: 'srv-1' },
          { name: 'pve2', nodeId: 2, online: true, ip: '10.0.0.2', votes: 1, serverId: 'srv-2' },
          { name: 'pve3', nodeId: 3, online: false, ip: '10.0.0.3', votes: 1, serverId: 'srv-3' },
        ],
      },
    },
    ...overrides,
  });
}

export function cephStatus(overrides: MessageInitShape<typeof PluginStatusSchema> = {}): PluginStatus {
  return base('ceph', {
    state: PluginHealthState.DEGRADED,
    reasons: ['1 of 3 OSDs out'],
    detail: {
      case: 'ceph',
      value: {
        fsid: '0b9a4c2e-1111-2222-3333-444455556666',
        health: 'HEALTH_WARN',
        checks: [{ code: 'OSD_DOWN', severity: 'HEALTH_WARN', summary: '1 osds down' }],
        mons: 3,
        quorumNames: ['node-01', 'node-02', 'node-03'],
        osdsTotal: 3,
        osdsUp: 3,
        osdsIn: 2,
        pgsTotal: 129n,
        pgStates: [{ state: 'active+clean', count: 129n }],
        bytesUsed: 3n * 1024n ** 3n,
        bytesAvail: 297n * 1024n ** 3n,
        bytesTotal: 300n * 1024n ** 3n,
        osds: [
          { id: 0, name: 'osd.0', host: 'node-01', up: true, in: true, crushWeight: 0.1, deviceClass: 'ssd', serverId: 'srv-1' },
          { id: 1, name: 'osd.1', host: 'node-02', up: true, in: true, crushWeight: 0.1, deviceClass: 'ssd', serverId: 'srv-2' },
          { id: 2, name: 'osd.2', host: 'node-03', up: true, in: false, crushWeight: 0.1, deviceClass: 'ssd', serverId: 'srv-3' },
        ],
      },
    },
    ...overrides,
  });
}

export function keepalivedStatus(overrides: MessageInitShape<typeof PluginStatusSchema> = {}): PluginStatus {
  return base('ha-keepalived', {
    members: [
      { serverId: 'srv-1', serverName: 'lb-01', healthy: true },
      { serverId: 'srv-2', serverName: 'lb-02', healthy: true },
    ],
    detail: {
      case: 'keepalived',
      value: {
        vips: [
          { instance: 'VI_1', virtualRouterId: 51, interface: 'eth0', address: '10.0.0.100/24', holderServerIds: ['srv-1'] },
          { instance: 'VI_2', virtualRouterId: 52, interface: 'eth0', address: '10.0.0.101/24', holderServerIds: [] },
        ],
        members: [
          { serverId: 'srv-2', serverName: 'lb-02', reachable: true, serviceActive: true, priority: 140, heldVips: [] },
          { serverId: 'srv-1', serverName: 'lb-01', reachable: true, serviceActive: true, priority: 150, heldVips: ['10.0.0.100/24'] },
        ],
      },
    },
    ...overrides,
  });
}

export function patroniStatus(overrides: MessageInitShape<typeof PluginStatusSchema> = {}): PluginStatus {
  return base('ha-patroni', {
    detail: {
      case: 'patroni',
      value: {
        scope: 'pg-main',
        leader: 'pg2',
        paused: false,
        sourceServerId: 'srv-1',
        members: [
          { name: 'pg1', role: 'replica', state: 'streaming', host: '10.0.0.11', port: 5432, timeline: 4n, lagBytes: 0n, serverId: 'srv-1' },
          { name: 'pg2', role: 'leader', state: 'running', host: '10.0.0.12', port: 5432, timeline: 4n, serverId: 'srv-2' },
          { name: 'pg3', role: 'replica', state: 'stopped', host: '10.0.0.13', port: 5432, timeline: 3n, lagBytes: 0n, serverId: 'srv-3' },
        ],
      },
    },
    ...overrides,
  });
}

export function redisStatus(overrides: MessageInitShape<typeof PluginStatusSchema> = {}): PluginStatus {
  return base('ha-redis-sentinel', {
    detail: {
      case: 'redis',
      value: {
        sourceServerId: 'srv-1',
        masters: [
          {
            name: 'mymaster',
            ip: '10.0.0.21',
            port: 6379,
            flags: ['master'],
            numReplicas: 2,
            numOtherSentinels: 2,
            quorum: 2,
            quorumOk: true,
            ok: true,
            seenBySentinels: 3,
          },
        ],
        sentinels: [
          { serverId: 'srv-1', serverName: 'node-01', reachable: true, masters: 1 },
          { serverId: 'srv-2', serverName: 'node-02', reachable: true, masters: 1 },
          { serverId: 'srv-3', serverName: 'node-03', reachable: false, error: 'agent not connected' },
        ],
      },
    },
    ...overrides,
  });
}

/** A Proxmox VE join plan: preflight on the new node, join in password mode, then the panel row. */
export function pveJoinPlan(overrides: MessageInitShape<typeof PluginPlanSchema> = {}): PluginPlan {
  return create(PluginPlanSchema, {
    clusterType: 'proxmox',
    operation: 'join',
    summary: 'join 1 node(s) to Proxmox VE cluster pve',
    warnings: ['node-04 has guests; pvecm add refuses nodes with VMs'],
    destructive: false,
    steps: [
      { name: 'preflight-node-04', batch: 0, kind: 'agent', serverId: 'srv-4', actionJson: '{"pve":{"op":"preflight"}}' },
      { name: 'join-node-04', batch: 1, kind: 'agent', serverId: 'srv-4', role: 'node', actionJson: '{"pve":{"op":"join","peer":"10.0.0.1"}}', needsSecret: true },
      { name: 'wait-quorum', batch: 2, kind: 'poll', serverId: 'srv-1' },
      { name: 'membership-node-04', batch: 3, kind: 'membership_add', serverId: 'srv-4' },
    ],
    ...overrides,
  } as MessageInitShape<typeof PluginPlanSchema>);
}

/** A destructive Proxmox VE removal plan (pvecm delnode on a remaining node). */
export function pveRemovePlan(overrides: MessageInitShape<typeof PluginPlanSchema> = {}): PluginPlan {
  return create(PluginPlanSchema, {
    clusterType: 'proxmox',
    operation: 'remove',
    summary: 'remove node-03 from Proxmox VE cluster pve',
    destructive: true,
    steps: [
      { name: 'delnode-pve3', batch: 0, kind: 'agent', serverId: 'srv-1', actionJson: '{"pve":{"op":"delnode","node":"pve3"}}' },
      { name: 'membership-node-03', batch: 1, kind: 'membership_remove', serverId: 'srv-3' },
    ],
    ...overrides,
  } as MessageInitShape<typeof PluginPlanSchema>);
}
