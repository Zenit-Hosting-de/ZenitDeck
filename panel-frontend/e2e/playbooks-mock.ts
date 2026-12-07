import { expect, type Page } from '@playwright/test';
import { ConnectFailure, ConnectStream, type ConnectHandler } from './connect-mock';

/**
 * Mock data and handlers for the playbooks e2e tests (PlaybookService and
 * the RolloutService watch of the run wizard), on top of connect-mock.ts.
 * Messages are in proto3 JSON form (enums as names).
 */

export const USER = { id: 'u1', username: 'admin', displayName: 'Ada Admin', role: 'ROLE_ADMIN' };

const SERVERS = [
  { id: 's1', name: 'web-1', status: 'SERVER_STATUS_ONLINE', labels: {}, createdAt: '2026-12-01T08:00:00Z' },
  { id: 's2', name: 'web-2', status: 'SERVER_STATUS_ONLINE', labels: {}, createdAt: '2026-12-01T08:00:00Z' },
];

const DEFINITION = JSON.stringify({
  name: 'demo',
  title: 'Demo',
  parameters: [{ name: 'unit', type: 'string', default: 'nginx.service', required: true }],
  steps: [{ id: 'restart', name: 'Neustart', kind: 'service', action: { unit: '${unit}', operation: 'restart' } }],
});

export const PLAYBOOKS = [
  {
    id: 'pb-1',
    name: 'demo',
    title: 'Demo',
    description: 'Startet einen Dienst neu',
    definitionJson: DEFINITION,
    stepCount: 1,
    actionKinds: ['service'],
    createdAt: '2026-12-01T08:00:00Z',
    updatedAt: '2026-12-01T08:00:00Z',
  },
  {
    id: 'pb-b',
    name: 'server-haerten',
    title: 'Server härten',
    builtin: true,
    destructive: true,
    definitionJson: DEFINITION.replace('"demo"', '"server-haerten"'),
    stepCount: 1,
    actionKinds: ['service'],
  },
];

export interface PlaybooksCalls {
  plans: Record<string, unknown>[];
  runs: Record<string, unknown>[];
  creates: Record<string, unknown>[];
}

const PLAN = {
  id: 'plan-1',
  playbookId: 'pb-1',
  playbookName: 'demo',
  destructive: false,
  paramsJson: '{"unit":"nginx.service"}',
  expiresAt: new Date(Date.now() + 600_000).toISOString(),
  servers: SERVERS.map((s) => ({
    serverId: s.id,
    serverName: s.name,
    steps: [{ index: 0, id: 'restart', name: 'Neustart', kind: 'service', summary: 'restart nginx.service' }],
  })),
};

const RUN = {
  id: 'run-1',
  playbookId: 'pb-1',
  playbookName: 'demo',
  status: 'PLAYBOOK_RUN_STATUS_SUCCEEDED',
  paramsJson: '{"unit":"nginx.service"}',
  rolloutId: 'ro-1',
  serverCount: 2,
  createdBy: 'admin',
  createdAt: '2026-12-07T08:00:00Z',
  startedAt: '2026-12-07T08:00:01Z',
  finishedAt: '2026-12-07T08:00:30Z',
  steps: SERVERS.map((s) => ({
    serverId: s.id,
    serverName: s.name,
    index: 0,
    stepId: 'restart',
    name: 'Neustart',
    kind: 'service',
    status: 'PLAYBOOK_STEP_STATUS_SUCCEEDED',
    message: 'ok',
  })),
};

const ROLLOUT = { id: 'ro-1', name: 'demo', status: 'ROLLOUT_STATUS_SUCCEEDED', stepsTotal: 2, stepsSucceeded: 2 };

export function playbooksHandlers(calls: PlaybooksCalls): Record<string, ConnectHandler> {
  let signedIn = false;
  return {
    'AuthService/Me': () => (signedIn ? { user: USER } : new ConnectFailure('unauthenticated', 'no session', 401)),
    'AuthService/Login': () => ({ mfaRequired: true }),
    'AuthService/VerifyTotp': () => {
      signedIn = true;
      return { user: USER };
    },
    'ServerService/ListServers': () => ({ servers: SERVERS }),
    'LogicalClusterService/ListClusters': () => ({ clusters: [] }),
    'MetricsService/GetLatest': () => ({ latest: {} }),
    'MetricsService/WatchLatest': () => new ConnectStream([]),
    'PlaybookService/ListPlaybooks': () => ({ playbooks: PLAYBOOKS, schemaJson: '{}' }),
    'PlaybookService/GetPlaybook': (body) => {
      const p = PLAYBOOKS.find((x) => x.id === (body as { id: string }).id);
      return p ? { playbook: p } : new ConnectFailure('not_found', 'playbook not found', 404);
    },
    'PlaybookService/CreatePlaybook': (body) => {
      calls.creates.push(body as Record<string, unknown>);
      return { playbook: { ...PLAYBOOKS[0], id: 'pb-new', name: 'neu', title: 'Neu' } };
    },
    'PlaybookService/PlanPlaybook': (body) => {
      calls.plans.push(body as Record<string, unknown>);
      return { plan: PLAN };
    },
    'PlaybookService/RunPlaybook': (body) => {
      calls.runs.push(body as Record<string, unknown>);
      return { runId: RUN.id, rolloutId: RUN.rolloutId };
    },
    'PlaybookService/ListRuns': () => ({ runs: [RUN] }),
    'PlaybookService/GetRun': () => ({ run: RUN }),
    'RolloutService/GetRollout': () => ({ rollout: ROLLOUT }),
    'RolloutService/WatchRollout': () => new ConnectStream([{ rollout: ROLLOUT }]),
  };
}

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
