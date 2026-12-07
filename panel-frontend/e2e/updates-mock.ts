import { expect, type Page } from '@playwright/test';
import { ConnectFailure, ConnectStream, type ConnectHandler } from './connect-mock';

/**
 * Mock data and handlers for the updates e2e tests (UpdateService and the job
 * engine), on top of the generic Connect mock in connect-mock.ts. Messages are
 * in the proto3 JSON form (enums as names, 64-bit integers as strings).
 */

export const USER = { id: 'u1', username: 'admin', displayName: 'Ada Admin', role: 'ROLE_ADMIN' };

export const SERVER = {
  id: 'srv-1',
  name: 'web-01',
  status: 'SERVER_STATUS_ONLINE',
  labels: { env: 'prod' },
  agentVersion: '0.1.0',
  lastSeenAt: new Date().toISOString(),
  createdAt: '2026-12-01T08:00:00Z',
  inventory: {
    hostname: 'web-01.example',
    osName: 'Debian GNU/Linux',
    osVersion: '12',
    kernel: '6.1.0-18-amd64',
    arch: 'amd64',
  },
};

/** A package update as ListUpdates returns it. */
export function pkg(
  name: string,
  current: string,
  candidate: string,
  origin: string,
  security: boolean,
  severity = '',
) {
  return {
    name,
    arch: 'amd64',
    currentVersion: current,
    newVersion: candidate,
    origin,
    security,
    severity,
  };
}

export const PACKAGES = [
  pkg('openssl', '3.0.11-1', '3.0.13-1', 'bookworm-security', true, 'high'),
  pkg('curl', '7.88.1-10', '7.88.1-11', 'bookworm', false),
  pkg('linux-image-amd64', '6.1.0-18', '6.1.0-20', 'bookworm-security', true, 'critical'),
];

/** Update state of one server. */
export function serverUpdates(id: string, name: string, overrides: Record<string, unknown> = {}) {
  return {
    serverId: id,
    serverName: name,
    connected: true,
    manager: 'apt',
    updates: PACKAGES,
    securityCount: 2,
    totalCount: 3,
    rebootRequired: true,
    rebootReasons: ['linux-image-6.1.0-20-amd64'],
    refreshedAt: new Date(Date.now() - 5 * 60_000).toISOString(),
    securityInfoAvailable: true,
    ...overrides,
  };
}

export const FLEET = [
  { ...serverUpdates('srv-1', 'web-01'), labels: { env: 'prod' } },
  {
    ...serverUpdates('srv-2', 'db-01', {
      securityCount: 0,
      totalCount: 1,
      rebootRequired: false,
      updates: [],
    }),
    labels: { env: 'dev' },
  },
  {
    ...serverUpdates('srv-3', 'mail-01', {
      securityCount: 0,
      totalCount: 0,
      rebootRequired: false,
      updates: [],
      connected: false,
    }),
    labels: { env: 'prod' },
  },
];

/** Requests the handlers received, for assertions. */
export interface UpdatesCalls {
  list: Record<string, unknown>[];
  refresh: string[];
  install: Record<string, unknown>[];
  reboot: Record<string, unknown>[];
  cancel: string[];
  watch: Record<string, unknown>[];
  totp: number;
}

export function newCalls(): UpdatesCalls {
  return { list: [], refresh: [], install: [], reboot: [], cancel: [], watch: [], totp: 0 };
}

/** Options of {@link updatesHandlers}. */
export interface UpdatesMockOptions {
  /** RebootServer asks for a fresh second factor until VerifyTotp was called again. */
  freshMfaForReboot?: boolean;
  /** Capabilities GetServer reports; default: none (agent never connected). */
  capabilities?: Record<string, unknown>;
}

/** Events of a job: two progress lines, then success. */
function jobEvents(jobId: string) {
  const at = (s: number) => new Date(Date.now() - 10_000 + s * 1000).toISOString();
  return [
    { jobId, seq: '1', time: at(0), kind: 'JOB_EVENT_KIND_STATE', state: 'JOB_STATE_RUNNING' },
    {
      jobId,
      seq: '2',
      time: at(1),
      kind: 'JOB_EVENT_KIND_PROGRESS',
      state: 'JOB_STATE_RUNNING',
      message: 'apt-get update',
      percent: 40,
    },
    {
      jobId,
      seq: '3',
      time: at(2),
      kind: 'JOB_EVENT_KIND_LOG',
      state: 'JOB_STATE_RUNNING',
      message: 'Get:1 http://deb.debian.org bookworm InRelease',
    },
    {
      jobId,
      seq: '4',
      time: at(3),
      kind: 'JOB_EVENT_KIND_STATE',
      state: 'JOB_STATE_SUCCEEDED',
      resultJson: '{}',
    },
  ];
}

const KIND_BY_PREFIX: Record<string, string> = {
  r: 'updates.refresh',
  i: 'updates.install',
  b: 'updates.reboot',
};

/** Handlers for auth, servers, metrics (empty) and UpdateService. */
export function updatesHandlers(
  calls: UpdatesCalls,
  options: UpdatesMockOptions = {},
): Record<string, ConnectHandler> {
  // Stateful session, so that page.goto() after the login keeps the user signed in.
  let signedIn = false;
  let freshMfa = !options.freshMfaForReboot;
  let jobCounter = 0;
  const newJob = (prefix: string) => `${prefix}-${++jobCounter}`;
  return {
    'AuthService/Me': () =>
      signedIn ? { user: USER } : new ConnectFailure('unauthenticated', 'no session', 401),
    'AuthService/Login': () => ({ mfaRequired: true }),
    'AuthService/VerifyTotp': (body) => {
      if (signedIn) {
        calls.totp++;
        if ((body as { code?: string }).code !== '654321') {
          return new ConnectFailure('unauthenticated', 'invalid credentials', 401);
        }
        freshMfa = true;
      }
      signedIn = true;
      return { user: USER };
    },
    'ServerService/ListServers': () => ({ servers: [SERVER] }),
    'ServerService/GetServer': () => ({
      server: options.capabilities ? { ...SERVER, capabilities: options.capabilities } : SERVER,
    }),
    'MetricsService/GetLatest': () => ({ latest: {} }),
    'MetricsService/QueryRange': () => ({ series: [] }),
    'MetricsService/WatchLatest': () => new ConnectStream([]),
    'UpdateService/ListUpdates': (body) => {
      const req = body as { serverIds?: string[]; labels?: Record<string, string> };
      calls.list.push(req as Record<string, unknown>);
      const labels = req.labels ?? {};
      const servers = FLEET.filter(
        (s) =>
          (!req.serverIds?.length || req.serverIds.includes(s.serverId)) &&
          Object.entries(labels).every(([k, v]) => (s.labels as Record<string, string>)[k] === v),
      ).map((s) => Object.fromEntries(Object.entries(s).filter(([key]) => key !== 'labels')));
      return { servers };
    },
    'UpdateService/RefreshUpdates': (body) => {
      calls.refresh.push((body as { serverId: string }).serverId);
      return { jobId: newJob('r') };
    },
    'UpdateService/InstallUpdates': (body) => {
      calls.install.push(body as Record<string, unknown>);
      return { jobId: newJob('i') };
    },
    'UpdateService/RebootServer': (body) => {
      calls.reboot.push(body as Record<string, unknown>);
      if (!freshMfa) {
        return new ConnectFailure(
          'permission_denied',
          'fresh second factor required: verify your TOTP code again',
          403,
        );
      }
      return { jobId: newJob('b') };
    },
    'UpdateService/ListJobs': () => ({
      jobs: [
        {
          id: 'old-1',
          kind: 'updates.install',
          state: 'JOB_STATE_SUCCEEDED',
          targetKind: 'server',
          targetId: 'srv-1',
          createdBy: 'admin',
          createdAt: '2026-12-06T10:00:00Z',
          startedAt: '2026-12-06T10:00:05Z',
          lastMessage: '3 packages upgraded',
          percent: 100,
        },
      ],
    }),
    'UpdateService/GetJob': (body) => {
      const id = (body as { jobId: string }).jobId;
      return {
        job: {
          id,
          kind: KIND_BY_PREFIX[id.charAt(0)] ?? 'updates.install',
          state: 'JOB_STATE_RUNNING',
          targetKind: 'server',
          targetId: 'srv-1',
          createdBy: 'admin',
          createdAt: new Date().toISOString(),
          percent: -1,
        },
      };
    },
    'UpdateService/CancelJob': (body) => {
      const id = (body as { jobId: string }).jobId;
      calls.cancel.push(id);
      return { job: { id, kind: 'updates.install', state: 'JOB_STATE_CANCELED' } };
    },
    'UpdateService/WatchJob': (body) => {
      const req = body as { jobId: string; afterSeq?: string };
      calls.watch.push(req);
      return new ConnectStream(jobEvents(req.jobId));
    },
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
