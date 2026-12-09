import { ConnectFailure, ConnectStream, type ConnectHandler } from './connect-mock';
import { CLUSTER, SERVERS, USER, clustersHandlers, newCalls } from './clusters-mock';

/**
 * Mock data and handlers for the e2e tests of the cluster plugin status
 * (ClusterPluginService), on top of the clusters mock (auth, servers,
 * LogicalClusterService). The logical cluster "c1" gets the plugin type of
 * the test. Messages are in the proto3 JSON form (enums as names, 64-bit
 * integers as strings). OSD out/in change the state of the mock, so the
 * reload after an action reflects them.
 *
 * Membership plans (PlanMembers/ExecutePlan) render a small plan from the
 * request. With `changeOnExecute` the cluster "changes" on the first
 * ExecutePlan: the panel plans again and refuses, as the real panel does,
 * because a join now needs the Proxmox VE root password or a removal became
 * destructive (confirm_name and a fresh second factor).
 */

export type PluginType = 'proxmox' | 'ceph' | 'ha-keepalived' | 'ha-patroni' | 'ha-redis-sentinel';

/** Cluster names per type; the switchover and failover dialogs need them typed. */
export const CLUSTER_NAMES: Record<PluginType, string> = {
  proxmox: 'pve-prod',
  ceph: 'storage',
  'ha-keepalived': 'lb',
  'ha-patroni': 'pg-prod',
  'ha-redis-sentinel': 'cache',
};

/** Requests the plugin handlers received, for assertions. */
export interface PluginCalls {
  status: number;
  /** VerifyTotp calls after the login (fresh second factor). */
  totp: number;
  osd: Record<string, unknown>[];
  switchover: Record<string, unknown>[];
  failover: Record<string, unknown>[];
  plans: Record<string, unknown>[];
  executions: Record<string, unknown>[];
}

export function newPluginCalls(): PluginCalls {
  return { status: 0, totp: 0, osd: [], switchover: [], failover: [], plans: [], executions: [] };
}

/** Options of the plugin handlers. */
export interface PluginOptions {
  /** The first ExecutePlan finds a changed cluster (see the file comment). */
  changeOnExecute?: boolean;
}

interface PlanRequest {
  clusterId: string;
  operation?: string;
  members?: { serverId: string; roles?: string[] }[];
  confirmName?: string;
  pveRootPassword?: string;
}

/** The plan of a request; `changed` adds the root password or the destructive flag. */
function renderPlan(type: PluginType, req: PlanRequest, changed: boolean): Record<string, unknown> {
  const join = req.operation === 'PLUGIN_MEMBER_OPERATION_JOIN';
  const ids = (req.members ?? []).map((m) => m.serverId);
  const name = (id: string) => SERVERS.find((s) => s.id === id)?.name ?? id;
  const steps = ids.flatMap((id) =>
    join
      ? [
          { name: `preflight-${name(id)}`, batch: 0, kind: 'agent', serverId: id, actionJson: '{"pve":{"op":"preflight"}}' },
          {
            name: `join-${name(id)}`,
            batch: 1,
            kind: 'agent',
            serverId: id,
            actionJson: '{"pve":{"op":"join","peer":"10.0.0.1"}}',
            needsSecret: changed,
          },
          { name: `membership-${name(id)}`, batch: 2, kind: 'membership_add', serverId: id },
        ]
      : [{ name: `membership-${name(id)}`, batch: 0, kind: 'membership_remove', serverId: id }],
  );
  return {
    clusterType: type,
    operation: join ? 'join' : 'remove',
    summary: `${join ? 'join' : 'remove'} ${ids.length} member(s)`,
    warnings: changed ? ['the cluster changed since the last plan'] : [],
    destructive: !join && changed,
    steps,
  };
}

const iso = () => new Date().toISOString();
const GIB = 1024 ** 3;

const members = [
  { serverId: 'srv-1', serverName: 'web-01', healthy: true },
  { serverId: 'srv-2', serverName: 'web-02', healthy: true },
];

interface Osd {
  id: number;
  name: string;
  host: string;
  up: boolean;
  in: boolean;
  crushWeight: number;
  deviceClass: string;
  serverId: string;
}

function detail(type: PluginType, osds: Osd[]): Record<string, unknown> {
  switch (type) {
    case 'proxmox':
      return {
        pve: {
          clusterName: 'pve',
          quorate: true,
          expectedVotes: 2,
          totalVotes: 2,
          quorum: 2,
          nodes: [
            { name: 'pve1', nodeId: 1, online: true, ip: '10.0.0.1', votes: 1, serverId: 'srv-1' },
            { name: 'pve2', nodeId: 2, online: true, ip: '10.0.0.2', votes: 1, serverId: 'srv-2' },
          ],
          sourceServerId: 'srv-1',
        },
      };
    case 'ceph':
      return {
        ceph: {
          fsid: '0b9a4c2e-1111-2222-3333-444455556666',
          health: osds.every((o) => o.in) ? 'HEALTH_OK' : 'HEALTH_WARN',
          checks: osds.every((o) => o.in) ? [] : [{ code: 'OSD_OUT', severity: 'HEALTH_WARN', summary: '1 osds out' }],
          mons: 2,
          quorumNames: ['web-01', 'web-02'],
          osdsTotal: osds.length,
          osdsUp: osds.filter((o) => o.up).length,
          osdsIn: osds.filter((o) => o.in).length,
          pgsTotal: '129',
          pgStates: [{ state: 'active+clean', count: '129' }],
          bytesUsed: String(3 * GIB),
          bytesAvail: String(297 * GIB),
          bytesTotal: String(300 * GIB),
          osds,
          sourceServerId: 'srv-1',
        },
      };
    case 'ha-keepalived':
      return {
        keepalived: {
          vips: [
            { instance: 'VI_1', virtualRouterId: 51, interface: 'eth0', address: '10.0.0.100/24', holderServerIds: ['srv-1'] },
          ],
          members: [
            { serverId: 'srv-1', serverName: 'web-01', reachable: true, serviceActive: true, priority: 150, heldVips: ['10.0.0.100/24'] },
            { serverId: 'srv-2', serverName: 'web-02', reachable: true, serviceActive: true, priority: 140 },
          ],
        },
      };
    case 'ha-patroni':
      return {
        patroni: {
          scope: 'pg-main',
          leader: 'pg1',
          members: [
            { name: 'pg1', role: 'leader', state: 'running', host: '10.0.0.11', port: 5432, timeline: '4', serverId: 'srv-1' },
            { name: 'pg2', role: 'replica', state: 'streaming', host: '10.0.0.12', port: 5432, timeline: '4', lagBytes: '0', serverId: 'srv-2' },
          ],
          sourceServerId: 'srv-1',
        },
      };
    case 'ha-redis-sentinel':
      return {
        redis: {
          masters: [
            {
              name: 'mymaster',
              ip: '10.0.0.21',
              port: 6379,
              flags: ['master'],
              numReplicas: 1,
              numOtherSentinels: 1,
              quorum: 2,
              quorumOk: true,
              ok: true,
              seenBySentinels: 2,
            },
          ],
          sentinels: [
            { serverId: 'srv-1', serverName: 'web-01', reachable: true, masters: 1 },
            { serverId: 'srv-2', serverName: 'web-02', reachable: true, masters: 1 },
          ],
          sourceServerId: 'srv-1',
        },
      };
  }
}

/**
 * Handlers for a logical cluster of `type` with plugin status and actions.
 * `role` sets the role of the signed-in user (proto enum name).
 */
export function pluginHandlers(
  calls: PluginCalls,
  type: PluginType,
  role = 'ROLE_ADMIN',
  options: PluginOptions = {},
): Record<string, ConnectHandler> {
  const base = clustersHandlers(newCalls());
  const user = { ...USER, role };
  const name = CLUSTER_NAMES[type];
  const osds: Osd[] = [0, 1].map((id) => ({
    id,
    name: `osd.${id}`,
    host: `web-0${id + 1}`,
    up: true,
    in: true,
    crushWeight: 0.29,
    deviceClass: 'ssd',
    serverId: `srv-${id + 1}`,
  }));
  // A purge needs a fresh second factor (VerifyTotp after the login).
  let signedIn = false;
  let freshMfa = false;
  let changed = false;
  const withUser = (handler: ConnectHandler): ConnectHandler => (body) => {
    const res = handler(body);
    return res instanceof ConnectFailure ? res : { ...(res as object), user };
  };

  return {
    ...base,
    'AuthService/Me': (body) => {
      const res = base['AuthService/Me'](body);
      return res instanceof ConnectFailure ? res : { user };
    },
    'AuthService/VerifyTotp': withUser((body) => {
      if (signedIn) {
        calls.totp++;
        freshMfa = true;
      }
      signedIn = true;
      return base['AuthService/VerifyTotp'](body);
    }),
    'LogicalClusterService/GetCluster': (body) => ({
      ...(base['LogicalClusterService/GetCluster'](body) as object),
      cluster: { ...CLUSTER, name, type, memberCount: members.length },
    }),
    'ClusterPluginService/GetPluginStatus': () => {
      calls.status++;
      const degraded = osds.some((o) => !o.in);
      return {
        status: {
          clusterId: 'c1',
          clusterName: name,
          clusterType: type,
          state: degraded ? 'PLUGIN_HEALTH_STATE_DEGRADED' : 'PLUGIN_HEALTH_STATE_HEALTHY',
          reasons: degraded ? ['1 of 2 OSDs out'] : [],
          members,
          observedAt: iso(),
          ...detail(type, osds),
        },
      };
    },
    'ClusterPluginService/CephOsdAction': (body) => {
      const req = body as { osdId?: number; op: string; confirmName?: string };
      calls.osd.push(req as Record<string, unknown>);
      const osd = osds.find((o) => o.id === (req.osdId ?? 0));
      if (!osd) {
        return new ConnectFailure('not_found', 'no such osd', 404);
      }
      if (req.op === 'CEPH_OSD_OP_OUT') {
        osd.in = false;
      } else if (req.op === 'CEPH_OSD_OP_IN') {
        osd.in = true;
      } else if (req.op === 'CEPH_OSD_OP_PURGE') {
        if (!freshMfa) {
          return new ConnectFailure(
            'permission_denied',
            'fresh second factor required: verify your TOTP code again',
            403,
          );
        }
        if (req.confirmName !== osd.name) {
          return new ConnectFailure('failed_precondition', `confirm_name must be ${osd.name}`, 400);
        }
        osds.splice(osds.indexOf(osd), 1);
      }
      return { message: `${osd.name}: ${req.op.replace('CEPH_OSD_OP_', '').toLowerCase()} done`, auditId: 'a1' };
    },
    'ClusterPluginService/PatroniSwitchover': (body) => {
      calls.switchover.push(body as Record<string, unknown>);
      return { message: 'switchover to pg2 scheduled', auditId: 'a2' };
    },
    'ClusterPluginService/RedisFailover': (body) => {
      calls.failover.push(body as Record<string, unknown>);
      return { message: 'failover of mymaster started', auditId: 'a3' };
    },
    'ClusterPluginService/PlanMembers': (body) => {
      calls.plans.push(body as Record<string, unknown>);
      return { plan: renderPlan(type, body as PlanRequest, changed) };
    },
    'ClusterPluginService/ExecutePlan': (body) => {
      const req = body as PlanRequest;
      calls.executions.push(req as unknown as Record<string, unknown>);
      if (options.changeOnExecute) {
        changed = true;
      }
      // The panel plans again with the current state before it runs anything.
      const plan = renderPlan(type, req, changed) as { destructive: boolean; steps: { needsSecret?: boolean }[] };
      if (plan.destructive) {
        if (role !== 'ROLE_ADMIN') {
          return new ConnectFailure('permission_denied', 'a destructive plan requires the role admin', 403);
        }
        if (req.confirmName !== name) {
          return new ConnectFailure(
            'failed_precondition',
            'destructive plan: confirm_name must be the cluster name',
            400,
          );
        }
        if (!freshMfa) {
          return new ConnectFailure(
            'permission_denied',
            'fresh second factor required: verify your TOTP code again',
            403,
          );
        }
      }
      if (plan.steps.some((s) => s.needsSecret) && !req.pveRootPassword) {
        return new ConnectFailure('invalid_argument', 'the plan needs pve_root_password', 400);
      }
      return { jobId: 'job-plan-1', plan, auditId: 'a4' };
    },
    'UpdateService/GetJob': (body) => ({
      job: {
        id: (body as { jobId: string }).jobId,
        kind: 'clusterplugins.plan',
        state: 'JOB_STATE_RUNNING',
        targetKind: 'logical_cluster',
        targetId: 'c1',
        createdBy: 'admin',
        createdAt: iso(),
        percent: -1,
      },
    }),
    'UpdateService/WatchJob': (body) => {
      const jobId = (body as { jobId: string }).jobId;
      return new ConnectStream([
        { jobId, seq: '1', time: iso(), kind: 'JOB_EVENT_KIND_STATE', state: 'JOB_STATE_RUNNING' },
        { jobId, seq: '2', time: iso(), kind: 'JOB_EVENT_KIND_LOG', message: 'batch 1/3 done' },
        { jobId, seq: '3', time: iso(), kind: 'JOB_EVENT_KIND_STATE', state: 'JOB_STATE_SUCCEEDED', resultJson: '{}' },
      ]);
    },
  };
}
