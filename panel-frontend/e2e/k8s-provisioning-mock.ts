import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { expect, type Page } from '@playwright/test';
import { ConnectFailure, ConnectStream, type ConnectHandler } from './connect-mock';

/**
 * Mock data and handlers for the Kubernetes provisioning e2e tests
 * (ProvisioningService), on top of the generic Connect mock in
 * connect-mock.ts. Messages are in the proto3 JSON form (enums as names,
 * 64-bit integers as strings). The configuration schema is the real k3s
 * schema of the panel (panel/internal/clustertypes/kubedist/schemas).
 */

export type MockRole = 'ROLE_READONLY' | 'ROLE_OPERATOR' | 'ROLE_ADMIN';

const K3S_SCHEMA = readFileSync(
  join(__dirname, '../../panel/internal/clustertypes/kubedist/schemas/k3s.json'),
  'utf8',
);

export function user(role: MockRole) {
  return { id: 'u1', username: 'ada', displayName: 'Ada Admin', role };
}

function server(id: string, name: string, online = true) {
  return {
    id,
    name,
    status: online ? 'SERVER_STATUS_ONLINE' : 'SERVER_STATUS_OFFLINE',
    labels: {},
    agentVersion: '0.1.0',
    lastSeenAt: new Date().toISOString(),
    createdAt: '2026-12-01T08:00:00Z',
    inventory: {
      osId: 'ubuntu',
      osName: 'Ubuntu',
      osVersion: '24.04',
      arch: 'amd64',
      cpuCount: 4,
      memoryTotalBytes: String(8 * 1024 ** 3),
    },
  };
}

export const SERVERS = [
  server('srv-1', 'cp-1'),
  server('srv-2', 'w-1'),
  server('srv-3', 'w-2', false),
];

const NAMES: Record<string, string> = { 'srv-1': 'cp-1', 'srv-2': 'w-1', 'srv-3': 'w-2' };

const DISTRIBUTIONS = [
  {
    name: 'k3s',
    versions: ['v1.31.4+k3s1', 'v1.30.8+k3s1'],
    defaultVersion: 'v1.31.4+k3s1',
    configSchemaJson: K3S_SCHEMA,
    cnis: ['flannel', 'none'],
    ingresses: ['traefik', 'none'],
    storageClasses: ['local-path', 'none'],
    artifactMirrorUrl: 'https://mirror.example.com/k3s',
  },
  { name: 'rke2', versions: [], configSchemaJson: '{"type":"object","properties":{}}' },
];

interface Member {
  serverId: string;
  role: string;
}

function steps(members: Member[], status?: (i: number) => string) {
  const cp = members.filter((m) => m.role === 'PROV_NODE_ROLE_CONTROL_PLANE');
  const workers = members.filter((m) => m.role !== 'PROV_NODE_ROLE_CONTROL_PLANE');
  const list: Record<string, unknown>[] = [];
  cp.forEach((m) => {
    list.push({
      batch: 1,
      kind: 'agent',
      op: 'install',
      name: `install k3s server on ${NAMES[m.serverId]}`,
      serverId: m.serverId,
    });
    list.push({
      batch: 1,
      kind: 'wait_ready',
      name: `wait for ${NAMES[m.serverId]}`,
      serverId: m.serverId,
    });
  });
  workers.forEach((m) => {
    list.push({
      batch: 2,
      kind: 'agent',
      op: 'install',
      name: `install k3s agent on ${NAMES[m.serverId]}`,
      serverId: m.serverId,
    });
  });
  list.push({
    batch: 3,
    kind: 'bootstrap',
    name: 'install cluster agent',
    serverId: cp[0]?.serverId ?? '',
  });
  list.push({ batch: 3, kind: 'finalize', name: 'finalize' });
  return list.map((s, index) => ({ index, ...s, status: status ? status(index) : '' }));
}

/** Requests the handlers received, for assertions. */
export interface ProvisioningCalls {
  preflights: Record<string, unknown>[];
  plans: Record<string, unknown>[];
  creates: Record<string, unknown>[];
}

export function newCalls(): ProvisioningCalls {
  return { preflights: [], plans: [], creates: [] };
}

/** Options of {@link provisioningHandlers}. */
export interface ProvisioningMockOptions {
  role?: MockRole;
  /** The worker's agent is offline: a blocking preflight check. */
  blockWorker?: boolean;
  /** Number of GetProvisioningRun calls before the run succeeds. */
  runPolls?: number;
}

/** Handlers for auth, servers and ProvisioningService. */
export function provisioningHandlers(
  calls: ProvisioningCalls,
  options: ProvisioningMockOptions = {},
): Record<string, ConnectHandler> {
  const role = options.role ?? 'ROLE_ADMIN';
  let signedIn = false;
  let members: Member[] = [];
  let polls = 0;
  const plan = (status?: (i: number) => string) => ({
    runId: 'run-1',
    clusterId: 'cl-1',
    clusterName: 'prod',
    distribution: 'k3s',
    operation: 'create',
    summary: `create k3s cluster prod with ${members.length} nodes`,
    warnings: ['w-1 has less than 2048 MiB memory'],
    destructive: false,
    batches: 3,
    steps: steps(members, status),
    expiresAt: new Date(Date.now() + 30 * 60_000).toISOString(),
  });

  return {
    'AuthService/Me': () =>
      signedIn ? { user: user(role) } : new ConnectFailure('unauthenticated', 'no session', 401),
    'AuthService/Login': () => ({ mfaRequired: true }),
    'AuthService/VerifyTotp': () => {
      signedIn = true;
      return { user: user(role) };
    },
    'ServerService/ListServers': () => ({ servers: SERVERS }),
    'ServerService/GetServer': () => ({ server: SERVERS[0] }),
    'MetricsService/GetLatest': () => ({ latest: {} }),
    'MetricsService/QueryRange': () => ({ series: [] }),
    'MetricsService/WatchLatest': () => new ConnectStream([]),
    'ProvisioningService/GetDistributions': () => ({ distributions: DISTRIBUTIONS }),
    'ProvisioningService/PreflightCluster': (body) => {
      const req = body as { members?: Member[] };
      calls.preflights.push(body as Record<string, unknown>);
      const checks: Record<string, unknown>[] = [
        { name: 'control_plane_count', ok: true, blocking: true },
      ];
      for (const m of req.members ?? []) {
        const blocked = options.blockWorker && m.role === 'PROV_NODE_ROLE_WORKER';
        checks.push({
          name: 'agent_online',
          serverId: m.serverId,
          ok: !blocked,
          blocking: true,
          message: blocked ? 'agent is not connected' : '',
        });
        checks.push({
          name: 'os_supported',
          serverId: m.serverId,
          ok: true,
          blocking: true,
          message: 'ubuntu 24.04',
        });
      }
      checks.push({
        name: 'resources',
        serverId: 'srv-2',
        ok: false,
        blocking: false,
        message: '1024 MiB < 2048 MiB',
      });
      return { report: { ok: !checks.some((c) => c['blocking'] && !c['ok']), checks } };
    },
    'ProvisioningService/PlanCreateCluster': (body) => {
      calls.plans.push(body as Record<string, unknown>);
      members = (body as { members?: Member[] }).members ?? [];
      return { plan: plan() };
    },
    'ProvisioningService/CreateCluster': (body) => {
      calls.creates.push(body as Record<string, unknown>);
      return {
        run: {
          plan: plan(() => 'pending'),
          status: 'PROV_RUN_STATUS_QUEUED',
          jobId: 'job-1',
          createdBy: 'ada',
          confirmedBy: 'ada',
          createdAt: new Date().toISOString(),
        },
      };
    },
    'ProvisioningService/GetProvisioningRun': () => {
      polls++;
      const done = polls > (options.runPolls ?? 1);
      return {
        run: {
          plan: plan((i) => (done || i < 2 ? 'succeeded' : 'running')),
          status: done ? 'PROV_RUN_STATUS_SUCCEEDED' : 'PROV_RUN_STATUS_RUNNING',
          jobId: 'job-1',
          currentBatch: done ? 3 : 2,
          confirmedBy: 'ada',
          createdAt: new Date().toISOString(),
          startedAt: new Date().toISOString(),
          ...(done ? { finishedAt: new Date().toISOString() } : {}),
        },
      };
    },
    'UpdateService/GetJob': () => ({
      job: {
        id: 'job-1',
        kind: 'k8s.provision',
        state: 'JOB_STATE_SUCCEEDED',
        targetKind: 'k8s_cluster',
        targetId: 'cl-1',
        createdBy: 'ada',
        createdAt: new Date().toISOString(),
        attempts: 1,
        maxAttempts: 1,
        percent: 100,
      },
    }),
    'UpdateService/WatchJob': () =>
      new ConnectStream([
        {
          jobId: 'job-1',
          seq: '1',
          time: new Date().toISOString(),
          kind: 'JOB_EVENT_KIND_LOG',
          state: 'JOB_STATE_RUNNING',
          message: 'batch 1: install k3s server on cp-1',
          percent: -1,
        },
        {
          jobId: 'job-1',
          seq: '2',
          time: new Date().toISOString(),
          kind: 'JOB_EVENT_KIND_STATE',
          state: 'JOB_STATE_SUCCEEDED',
          message: '',
          percent: -1,
        },
      ]),
  };
}

/** Signs in through the login page (mocked AuthService). */
export async function login(page: Page): Promise<void> {
  await page.goto('/');
  await expect(page).toHaveURL(/\/login/);
  await page.getByLabel('Benutzername').fill('ada');
  await page.getByLabel('Passwort').fill('geheim');
  await page.getByRole('button', { name: 'Weiter' }).click();
  await page.getByLabel('Einmalcode').fill('123456');
  await page.getByRole('button', { name: 'Anmelden' }).click();
  await expect(page).toHaveURL(/\/servers$/);
}
