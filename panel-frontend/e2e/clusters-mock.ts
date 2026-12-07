import { expect, type Page } from '@playwright/test';
import { ConnectFailure, ConnectStream, type ConnectHandler } from './connect-mock';

/**
 * Mock data and handlers for the clusters and rollouts e2e tests
 * (LogicalClusterService, RolloutService incl. the WatchRollout stream,
 * MaintenanceService and the job engine for the drift check), on top of the
 * generic Connect mock in connect-mock.ts. Messages are in the proto3 JSON
 * form (enums as names, 64-bit integers as strings).
 */

export const USER = { id: 'u1', username: 'admin', displayName: 'Ada Admin', role: 'ROLE_ADMIN' };

const iso = (offsetMs: number) => new Date(Date.now() + offsetMs).toISOString();

export const SERVERS = [
  { id: 'srv-1', name: 'web-01', status: 'SERVER_STATUS_ONLINE', labels: { env: 'prod' } },
  { id: 'srv-2', name: 'web-02', status: 'SERVER_STATUS_ONLINE', labels: { env: 'prod' } },
  { id: 'srv-3', name: 'web-03', status: 'SERVER_STATUS_ONLINE', labels: { env: 'prod' } },
  { id: 'srv-4', name: 'db-01', status: 'SERVER_STATUS_OFFLINE', labels: { env: 'dev' } },
].map((s) => ({ ...s, agentVersion: '0.1.0', lastSeenAt: iso(0), createdAt: '2026-12-01T08:00:00Z' }));

export const CLUSTER = {
  id: 'c1',
  name: 'web',
  type: 'generic',
  description: 'Webserver der Produktion',
  configJson: '{}',
  memberCount: 2,
  createdBy: 'admin',
  createdAt: '2026-12-01T08:00:00Z',
  updatedAt: '2026-12-01T08:00:00Z',
};

const member = (id: string, name: string, roles: string[]) => ({
  serverId: id,
  serverName: name,
  roles,
  status: 'SERVER_STATUS_ONLINE',
  connected: true,
  addedAt: '2026-12-01T08:00:00Z',
});

const ITEM = {
  id: 'i1',
  clusterId: 'c1',
  name: 'kernel',
  kind: 'sysctl',
  specJson: '{"values":{"vm.swappiness":"10"}}',
  roles: [] as string[],
  version: 1,
  updatedBy: 'admin',
  updatedAt: '2026-12-01T08:00:00Z',
};

const KINDS = [
  { kind: 'sysctl', description: 'Kernel-Parameter', schemaJson: '{}' },
  { kind: 'ntp', description: 'Zeitsynchronisation', schemaJson: '{}' },
  { kind: 'packages', description: 'Pakete', schemaJson: '{}' },
];

const STRATEGY = {
  batchSize: 1,
  maxFailures: 0,
  pauseBetweenSeconds: 0,
  healthCheck: { requireOnline: true, unitsActive: [], waitSeconds: 60 },
};

type StepStatus = 'PENDING' | 'RUNNING' | 'SUCCEEDED' | 'FAILED';

/** A reconcile rollout over web-01 and web-02 (one server per batch). */
export function rollout(status: string, steps: [StepStatus, StepStatus]) {
  const step = (i: number, id: string, name: string, s: StepStatus) => ({
    id: `st-${i}`,
    index: i,
    batch: i,
    serverId: id,
    serverName: name,
    status: `ROLLOUT_STEP_STATUS_${s}`,
    message: s === 'SUCCEEDED' ? '1 Element angewandt' : '',
  });
  const done = steps.filter((s) => s === 'SUCCEEDED').length;
  return {
    id: 'ro-1',
    name: 'web angleichen',
    kind: 'cluster.reconcile',
    status: `ROLLOUT_STATUS_${status}`,
    target: { cluster: { clusterId: 'c1', roles: [] } },
    action: { reconcile: { clusterId: 'c1', itemIds: ['i1'] } },
    strategy: STRATEGY,
    clusterId: 'c1',
    currentBatch: steps[1] === 'PENDING' ? 0 : 1,
    totalBatches: 2,
    stepsTotal: 2,
    stepsSucceeded: done,
    createdBy: 'admin',
    createdAt: iso(-60_000),
    startedAt: iso(-55_000),
    ...(status === 'SUCCEEDED' ? { finishedAt: iso(0) } : {}),
    batches: [
      { index: 0, steps: [step(0, 'srv-1', 'web-01', steps[0])] },
      { index: 1, steps: [step(1, 'srv-2', 'web-02', steps[1])] },
    ],
  };
}

/** Requests the handlers received, for assertions. */
export interface ClustersCalls {
  create: Record<string, unknown>[];
  add: Record<string, unknown>[];
  putItem: Record<string, unknown>[];
  checkDrift: string[];
  reconcile: Record<string, unknown>[];
  pause: string[];
  abort: string[];
  setMaintenance: Record<string, unknown>[];
  start: Record<string, unknown>[];
  totp: number;
}

export function newCalls(): ClustersCalls {
  return { create: [], add: [], putItem: [], checkDrift: [], reconcile: [], pause: [], abort: [], setMaintenance: [], start: [], totp: 0 };
}

/** Handlers for auth, servers, metrics (empty), clusters, rollouts, maintenance and jobs. */
export function clustersHandlers(calls: ClustersCalls): Record<string, ConnectHandler> {
  // Stateful, so that page.goto() after the login keeps the user signed in.
  let signedIn = false;
  let members = [member('srv-1', 'web-01', ['web']), member('srv-2', 'web-02', ['web'])];
  let items = [ITEM];
  let driftChecked = false;
  let current = rollout('RUNNING', ['SUCCEEDED', 'RUNNING']);
  // Rollouts that reboot need a fresh second factor (VerifyTotp after the login).
  let freshMfa = false;

  const health = () => ({
    clusterId: 'c1',
    state: 'CLUSTER_HEALTH_STATE_DEGRADED',
    membersTotal: members.length,
    membersOnline: members.length,
    alertsFiring: 1,
    cpu: { avg: 12.5, max: 20, samples: members.length },
    memory: { avg: 40, max: 50, samples: members.length },
    disk: { avg: 30, max: 35, samples: members.length },
    driftInSync: driftChecked ? 1 : 0,
    driftOutOfSync: driftChecked ? 1 : 0,
    members: members.map((m) => ({
      serverId: m.serverId,
      serverName: m.serverName,
      online: true,
      hasMetrics: true,
      cpuPercent: 12.5,
      memPercent: 40,
      diskPercent: 30,
      roles: m.roles,
    })),
    reasons: ['1 alert firing'],
  });

  return {
    'AuthService/Me': () =>
      signedIn ? { user: USER } : new ConnectFailure('unauthenticated', 'no session', 401),
    'AuthService/Login': () => ({ mfaRequired: true }),
    'AuthService/VerifyTotp': () => {
      if (signedIn) {
        calls.totp++;
        freshMfa = true;
      }
      signedIn = true;
      return { user: USER };
    },
    'ServerService/ListServers': (body) => {
      const labels = (body as { labels?: Record<string, string> }).labels ?? {};
      return {
        servers: SERVERS.filter((s) =>
          Object.entries(labels).every(([k, v]) => (s.labels as Record<string, string>)[k] === v),
        ),
      };
    },
    'ServerService/GetServer': (body) => ({
      server: SERVERS.find((s) => s.id === (body as { id: string }).id) ?? SERVERS[0],
    }),
    'MetricsService/GetLatest': () => ({ latest: {} }),
    'MetricsService/QueryRange': () => ({ series: [] }),
    'MetricsService/WatchLatest': () => new ConnectStream([]),

    'LogicalClusterService/ListClusters': () => ({
      clusters: [{ ...CLUSTER, memberCount: members.length }],
      types: [{ type: 'generic', configSchemaJson: '{}', capabilities: [] }],
    }),
    'LogicalClusterService/GetCluster': () => ({
      cluster: { ...CLUSTER, memberCount: members.length },
      members,
    }),
    'LogicalClusterService/CreateCluster': (body) => {
      calls.create.push(body as Record<string, unknown>);
      return { cluster: { ...CLUSTER, ...(body as object), id: 'c2', memberCount: 0 } };
    },
    'LogicalClusterService/AddMembers': (body) => {
      const req = body as { members: { serverId: string; roles?: string[] }[] };
      calls.add.push(req as unknown as Record<string, unknown>);
      for (const m of req.members) {
        const s = SERVERS.find((x) => x.id === m.serverId)!;
        members = [...members, member(s.id, s.name, m.roles ?? [])];
      }
      return { members };
    },
    'LogicalClusterService/GetClusterHealth': () => ({ health: health() }),
    'LogicalClusterService/ListConfigItems': () => ({ items, kinds: KINDS }),
    'LogicalClusterService/PutConfigItem': (body) => {
      const req = body as { name: string; kind: string; specJson: string; roles?: string[] };
      calls.putItem.push(req as unknown as Record<string, unknown>);
      const item = { ...ITEM, id: `i${items.length + 1}`, name: req.name, kind: req.kind, specJson: req.specJson, roles: req.roles ?? [] };
      items = [...items, item];
      return { item };
    },
    'LogicalClusterService/CheckDrift': (body) => {
      calls.checkDrift.push((body as { clusterId: string }).clusterId);
      driftChecked = true;
      return { jobId: 'd-1' };
    },
    'LogicalClusterService/GetDriftReport': () =>
      driftChecked
        ? {
            entries: [
              {
                serverId: 'srv-1', serverName: 'web-01', itemId: 'i1', itemName: 'kernel', kind: 'sysctl',
                inSync: true, checkedAt: iso(0),
              },
              {
                serverId: 'srv-2', serverName: 'web-02', itemId: 'i1', itemName: 'kernel', kind: 'sysctl',
                inSync: false, checkedAt: iso(0),
                diffs: [{ path: 'values.vm.swappiness', expected: '10', actual: '60' }],
              },
            ],
            inSync: 1,
            outOfSync: 1,
          }
        : { entries: [], unchecked: items.length * members.length },
    'LogicalClusterService/Reconcile': (body) => {
      calls.reconcile.push(body as Record<string, unknown>);
      current = rollout('RUNNING', ['SUCCEEDED', 'RUNNING']);
      return { rollout: current };
    },

    'RolloutService/StartRollout': (body) => {
      const req = body as {
        name?: string;
        dryRun?: boolean;
        action?: Record<string, unknown>;
        target?: Record<string, unknown>;
      };
      calls.start.push(req as Record<string, unknown>);
      const step = (i: number, id: string, name: string, status: string, message = '') => ({
        id: `p-${i}`, index: i, batch: i, serverId: id, serverName: name, status, message,
      });
      if (req.dryRun) {
        return {
          rollout: {
            name: req.name ?? '',
            kind: 'rollout',
            status: 'ROLLOUT_STATUS_PENDING',
            target: req.target,
            action: req.action,
            strategy: STRATEGY,
            totalBatches: 2,
            stepsTotal: 2,
            batches: [
              { index: 0, steps: [step(0, 'srv-1', 'web-01', 'ROLLOUT_STEP_STATUS_PENDING')] },
              { index: 1, steps: [step(1, 'srv-2', 'web-02', 'ROLLOUT_STEP_STATUS_SKIPPED', 'server is in maintenance')] },
            ],
          },
        };
      }
      if (req.action && 'reboot' in req.action && !freshMfa) {
        return new ConnectFailure(
          'permission_denied',
          'rollouts that may reboot servers require a fresh second factor',
          403,
        );
      }
      current = {
        ...rollout('RUNNING', ['SUCCEEDED', 'RUNNING']),
        id: 'ro-2',
        name: req.name ?? '',
        kind: 'rollout',
        action: req.action as never,
      };
      return { rollout: current };
    },
    'RolloutService/ListRollouts': () => ({ rollouts: [{ ...current, batches: [] }] }),
    'RolloutService/GetRollout': () => ({ rollout: current }),
    // The stream sends the running state, then the finished rollout and ends.
    'RolloutService/WatchRollout': () => {
      if (current.status !== 'ROLLOUT_STATUS_RUNNING') {
        return new ConnectStream([{ rollout: current }]);
      }
      const running = current;
      current = {
        ...rollout('SUCCEEDED', ['SUCCEEDED', 'SUCCEEDED']),
        id: running.id,
        name: running.name,
        kind: running.kind,
        action: running.action,
      };
      return new ConnectStream([{ rollout: running }, { rollout: current }]);
    },
    'RolloutService/PauseRollout': (body) => {
      calls.pause.push((body as { rolloutId: string }).rolloutId);
      current = { ...current, status: 'ROLLOUT_STATUS_PAUSED' };
      return { rollout: current };
    },
    'RolloutService/AbortRollout': (body) => {
      calls.abort.push((body as { rolloutId: string }).rolloutId);
      current = { ...current, status: 'ROLLOUT_STATUS_ABORTED', finishedAt: iso(0) };
      return { rollout: current };
    },

    'MaintenanceService/ListMaintenance': () => ({ windows: [] }),
    'MaintenanceService/SetMaintenance': (body) => {
      calls.setMaintenance.push(body as Record<string, unknown>);
      return { window: { ...(body as object), setBy: 'admin' } };
    },

    'UpdateService/GetJob': (body) => ({
      job: {
        id: (body as { jobId: string }).jobId,
        kind: 'cluster.drift_check',
        state: 'JOB_STATE_RUNNING',
        targetKind: 'cluster',
        targetId: 'c1',
        createdBy: 'admin',
        createdAt: iso(0),
        percent: -1,
      },
    }),
    'UpdateService/WatchJob': (body) => {
      const jobId = (body as { jobId: string }).jobId;
      return new ConnectStream([
        { jobId, seq: '1', time: iso(0), kind: 'JOB_EVENT_KIND_STATE', state: 'JOB_STATE_RUNNING' },
        { jobId, seq: '2', time: iso(0), kind: 'JOB_EVENT_KIND_STATE', state: 'JOB_STATE_SUCCEEDED', resultJson: '{}' },
      ]);
    },
  };
}

/** Prevents a rollout handler set from finishing on its own: the watch keeps the running state. */
export function holdRollout(handlers: Record<string, ConnectHandler>): Record<string, ConnectHandler> {
  const get = handlers['RolloutService/GetRollout'];
  return {
    ...handlers,
    'RolloutService/WatchRollout': () => new ConnectStream([get({}) as object]),
  };
}

/** Logs in through the mocked two-step login and lands on the server overview. */
export async function login(page: Page): Promise<void> {
  await page.goto('/');
  await expect(page).toHaveURL(/\/login/);
  await page.getByLabel('Benutzername').fill('admin');
  await page.getByLabel('Passwort').fill('geheim');
  await page.getByRole('button', { name: 'Weiter' }).click();
  await page.getByLabel('Einmalcode').fill('123456');
  await page.getByRole('button', { name: 'Anmelden' }).click();
  await expect(page).toHaveURL(/\/servers$/);
}
