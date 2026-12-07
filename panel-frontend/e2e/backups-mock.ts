import { ConnectFailure, type ConnectHandler } from './connect-mock';

/**
 * Mock data and handlers for the backups e2e tests (BackupService,
 * VeleroService) on top of connect-mock.ts. Messages are in the proto3 JSON
 * form (64-bit integers as strings, enums as names).
 */

export const USER = { id: 'u1', username: 'admin', displayName: 'Ada Admin', role: 'ROLE_ADMIN' };
export const SERVER = { id: 'srv-1', name: 'web-01', status: 'SERVER_STATUS_ONLINE', labels: {} };

const iso = (minutesAgo: number) => new Date(Date.now() - minutesAgo * 60_000).toISOString();

export const TARGET = {
  id: 't1',
  name: 'minio',
  endpoint: 'https://s3.example.test',
  bucket: 'backups',
  prefix: 'prod',
  region: '',
  pathStyle: true,
  accessKeyHint: 'AKIA…WXYZ',
  jobCount: 1,
  version: 1,
  createdAt: iso(600),
};

export const SNAPSHOT_ID = '0193c6a0-aaaa-7000-8000-000000000001';

export function run(id: string, kind: string, status: string, extra: Record<string, unknown> = {}) {
  return {
    id,
    jobId: 'j1',
    jobName: 'web-nightly',
    serverId: 'srv-1',
    serverName: 'web-01',
    kind,
    trigger: 'schedule',
    status,
    snapshotId: SNAPSHOT_ID,
    engine: 'builtin',
    files: '120',
    bytes: '1048576',
    storedBytes: '524288',
    createdAt: iso(60),
    startedAt: iso(60),
    finishedAt: iso(58),
    ...extra,
  };
}

export const JOB = {
  id: 'j1',
  name: 'web-nightly',
  description: '',
  enabled: true,
  targetId: 't1',
  targetName: 'minio',
  serverId: 'srv-1',
  serverName: 'web-01',
  sources: [
    { label: 'dir:/srv/app', directory: { path: '/srv/app', include: [], exclude: ['cache/*'] } },
    {
      label: 'postgres:app',
      database: { type: 'BACKUP_DATABASE_TYPE_POSTGRES', name: 'app', hasPassword: true },
    },
  ],
  schedule: '0 3 * * *',
  timezone: 'Europe/Berlin',
  retention: { keepLast: 7, keepDaily: 7 },
  engine: 'auto',
  restoreTestEnabled: true,
  restoreTestSchedule: '0 5 * * 0',
  nextRunAt: iso(-600),
  lastRun: run('r1', 'BACKUP_RUN_KIND_BACKUP', 'BACKUP_RUN_STATUS_SUCCEEDED'),
  lastRestoreTest: run('r0', 'BACKUP_RUN_KIND_RESTORE_TEST', 'BACKUP_RUN_STATUS_FAILED', {
    error: 'restore test failed',
    checks: [{ label: 'postgres:app', ok: false, message: 'pg_restore exited with 1' }],
  }),
  version: 3,
};

export interface BackupsCalls {
  createTarget: Record<string, unknown>[];
  runJob: Record<string, unknown>[];
  restore: Record<string, unknown>[];
  restoreTest: Record<string, unknown>[];
  totp: number;
}

export function newBackupsCalls(): BackupsCalls {
  return { createTarget: [], runJob: [], restore: [], restoreTest: [], totp: 0 };
}

/** Handlers for auth, servers and the backup services. Restore needs a fresh second factor. */
export function backupsHandlers(calls: BackupsCalls): Record<string, ConnectHandler> {
  let signedIn = false;
  let freshMfa = false;
  const targets: Record<string, unknown>[] = [TARGET];
  const runs = [JOB.lastRun, JOB.lastRestoreTest];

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
    'ServerService/ListServers': () => ({ servers: [SERVER] }),
    'MetricsService/GetOverview': () => ({}),
    'BackupService/ListTargets': () => ({ targets }),
    'BackupService/CreateTarget': (body) => {
      const req = body as Record<string, unknown>;
      calls.createTarget.push(req);
      const created = {
        id: 't2',
        name: req['name'],
        endpoint: req['endpoint'],
        bucket: req['bucket'],
        prefix: req['prefix'] ?? '',
        pathStyle: !!req['pathStyle'],
        accessKeyHint: 'AKIA…0000',
        version: 1,
      };
      targets.push(created);
      return created;
    },
    'BackupService/ListJobs': () => ({ jobs: [JOB] }),
    'BackupService/RunJob': (body) => {
      calls.runJob.push(body as Record<string, unknown>);
      const r = run('r2', 'BACKUP_RUN_KIND_BACKUP', 'BACKUP_RUN_STATUS_QUEUED', {
        trigger: 'manual',
        snapshotId: '',
      });
      runs.unshift(r);
      return { runs: [r] };
    },
    'BackupService/ListRuns': () => ({ runs }),
    'BackupService/ListSnapshots': () => ({
      snapshots: [
        {
          id: SNAPSHOT_ID,
          time: new Date(Date.now() - 3600_000).toISOString(),
          engine: 'builtin',
          hostname: 'web-01',
          sourceLabels: ['dir:/srv/app', 'postgres:app'],
          files: '120',
          bytes: '1048576',
          storedBytes: '524288',
        },
      ],
    }),
    'BackupService/Restore': (body) => {
      calls.restore.push(body as Record<string, unknown>);
      if (!freshMfa) {
        return new ConnectFailure(
          'permission_denied',
          'fresh second factor required: verify your TOTP code again',
          403,
        );
      }
      return { run: run('r3', 'BACKUP_RUN_KIND_RESTORE', 'BACKUP_RUN_STATUS_QUEUED') };
    },
    'BackupService/RunRestoreTest': (body) => {
      calls.restoreTest.push(body as Record<string, unknown>);
      return { runs: [run('r4', 'BACKUP_RUN_KIND_RESTORE_TEST', 'BACKUP_RUN_STATUS_QUEUED')] };
    },
  };
}
