import { expect, type Page } from '@playwright/test';
import { ConnectFailure, ConnectStream, type ConnectHandler } from './connect-mock';

/**
 * Mock data and handlers for the accounts e2e tests (AccountService for the
 * server tab "Benutzer", SSHKeyLibraryService for `/ssh-keys`), on top of the
 * generic Connect mock in connect-mock.ts. Messages are in the proto3 JSON
 * form (enums as names, 64-bit integers as strings). The handlers keep
 * state, so a created user or key shows up in the next list call.
 */

export const SERVER = {
  id: 'srv-1',
  name: 'web-01',
  status: 'SERVER_STATUS_ONLINE',
  labels: { env: 'prod' },
  agentVersion: '0.1.0',
  lastSeenAt: new Date().toISOString(),
  createdAt: '2026-12-01T08:00:00Z',
};

export const CLUSTER = { id: 'c1', name: 'prod-web', type: 'generic', memberCount: 1 };

/** A valid ed25519 public key (key bytes all 0x07) and its fingerprint. */
export const ED25519 =
  'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcH';
export const ED25519_FP = 'SHA256:gNSIRW+2Iyiuvsdp/bgjy38bvWHw6wQm3tuoXrl3WjQ';

type Json = Record<string, unknown>;

function user(name: string, uid: number, overrides: Json = {}): Json {
  return {
    name,
    uid,
    gid: uid,
    primaryGroup: name,
    groups: [],
    home: `/home/${name}`,
    shell: '/bin/bash',
    comment: '',
    sudo: 'SUDO_MODE_NONE',
    managedKeyCount: 0,
    ...overrides,
  };
}

/** Requests the handlers received, for assertions. */
export interface AccountsCalls {
  create: Json[];
  modify: Json[];
  sudo: Json[];
  remove: Json[];
  setKeys: Json[];
  createKey: Json[];
  assign: Json[];
  unassign: Json[];
  sync: Json[];
  totp: number;
}

export function newCalls(): AccountsCalls {
  return {
    create: [],
    modify: [],
    sudo: [],
    remove: [],
    setKeys: [],
    createKey: [],
    assign: [],
    unassign: [],
    sync: [],
    totp: 0,
  };
}

/** Options of {@link accountsHandlers}. */
export interface AccountsMockOptions {
  /** Role of the signed-in user (default admin). */
  role?: 'ROLE_READONLY' | 'ROLE_OPERATOR' | 'ROLE_ADMIN';
  /** DeleteServerUser asks for a fresh second factor until VerifyTotp was called again. */
  freshMfaForDelete?: boolean;
}

/** Events of a sync job: one line per server, then success. */
function jobEvents(jobId: string) {
  const at = (s: number) => new Date(Date.now() - 10_000 + s * 1000).toISOString();
  return [
    { jobId, seq: '1', time: at(0), kind: 'JOB_EVENT_KIND_STATE', state: 'JOB_STATE_RUNNING' },
    {
      jobId,
      seq: '2',
      time: at(1),
      kind: 'JOB_EVENT_KIND_LOG',
      state: 'JOB_STATE_RUNNING',
      message: 'web-01: deploy: 1 key written',
    },
    {
      jobId,
      seq: '3',
      time: at(2),
      kind: 'JOB_EVENT_KIND_STATE',
      state: 'JOB_STATE_SUCCEEDED',
      resultJson: '{}',
    },
  ];
}

/** Handlers for auth, servers, clusters, AccountService, SSHKeyLibraryService and job watching. */
export function accountsHandlers(
  calls: AccountsCalls,
  options: AccountsMockOptions = {},
): Record<string, ConnectHandler> {
  const USER = {
    id: 'u1',
    username: 'ada',
    displayName: 'Ada Admin',
    role: options.role ?? 'ROLE_ADMIN',
  };
  let signedIn = false;
  let freshMfa = !options.freshMfaForDelete;
  let jobCounter = 0;
  const users: Json[] = [
    user('root', 0, { system: true, protected: true, home: '/root', primaryGroup: 'root' }),
    user('ada', 1000, {
      groups: ['sudo'],
      sudo: 'SUDO_MODE_PASSWORD',
      comment: 'Ada',
      managedKeyCount: 1,
    }),
    user('deploy', 1001, { groups: ['docker'], managedKeyCount: 1 }),
  ];
  const groups = ['adm', 'docker', 'sudo', 'www-data'].map((name, i) => ({
    name,
    gid: 4 + i,
    members: [],
    system: true,
  }));
  const keys: Json[] = [
    {
      id: 'key-1',
      name: 'ada-laptop',
      ownerUserId: 'u1',
      ownerUsername: 'ada',
      type: 'ssh-ed25519',
      publicKey: ED25519,
      fingerprint: ED25519_FP,
      comment: 'ada@laptop',
      bits: 256,
      assignmentCount: 1,
      createdBy: 'ada',
      createdAt: '2026-12-01T10:00:00Z',
    },
    {
      id: 'key-2',
      name: 'ci-runner',
      type: 'ssh-ed25519',
      publicKey: 'ssh-ed25519 AAAA',
      fingerprint: 'SHA256:ci0000000000000000000000000000000000000000',
      comment: 'ci',
      bits: 256,
      expiresAt: new Date(Date.now() + 3 * 86_400_000).toISOString(),
      assignmentCount: 0,
      createdBy: 'ada',
      createdAt: '2026-12-02T10:00:00Z',
    },
  ];
  const assignments: Json[] = [
    {
      keyId: 'key-1',
      keyName: 'ada-laptop',
      fingerprint: ED25519_FP,
      target: { serverId: 'srv-1' },
      targetName: 'web-01',
      unixUser: 'deploy',
      createdBy: 'ada',
      createdAt: '2026-12-02T10:00:00Z',
    },
  ];
  const newJob = () => `sync-${++jobCounter}`;
  const fresh = () =>
    freshMfa
      ? undefined
      : new ConnectFailure(
          'permission_denied',
          'fresh second factor required: verify your TOTP code again',
          403,
        );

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
    'ServerService/GetServer': () => ({ server: SERVER }),
    'MetricsService/GetLatest': () => ({ latest: {} }),
    'MetricsService/QueryRange': () => ({ series: [] }),
    'MetricsService/WatchLatest': () => new ConnectStream([]),
    'LogicalClusterService/ListClusters': () => ({ clusters: [CLUSTER], types: [] }),

    'AccountService/ListServerUsers': (body) => {
      const req = body as { includeSystem?: boolean };
      return { users: users.filter((u) => req.includeSystem || !u['system']) };
    },
    'AccountService/ListServerGroups': () => ({ groups }),
    'AccountService/CreateServerUser': (body) => {
      const req = body as Json;
      calls.create.push(req);
      const created = user(String(req['name']), 1002, {
        groups: req['groups'] ?? [],
        shell: req['shell'] || '/bin/sh',
        comment: req['comment'] ?? '',
        sudo: req['sudo'] ?? 'SUDO_MODE_NONE',
      });
      users.push(created);
      return { user: created };
    },
    'AccountService/ModifyServerUser': (body) => {
      const req = body as Json;
      calls.modify.push(req);
      const u = users.find((x) => x['name'] === req['name'])!;
      if (req['locked'] !== undefined) {
        u['locked'] = req['locked'];
      }
      return { user: u };
    },
    'AccountService/SetServerSudo': (body) => {
      const req = body as Json;
      calls.sudo.push(req);
      const u = users.find((x) => x['name'] === req['name'])!;
      u['sudo'] = req['mode'];
      return { mode: req['mode'] };
    },
    'AccountService/DeleteServerUser': (body) => {
      const req = body as Json;
      calls.remove.push(req);
      const denied = fresh();
      if (denied) {
        return denied;
      }
      const i = users.findIndex((x) => x['name'] === req['name']);
      users.splice(i, 1);
      return {};
    },
    'AccountService/ListAuthorizedKeys': (body) => {
      const req = body as { user: string };
      const managed = {
        fingerprint: ED25519_FP,
        type: 'ssh-ed25519',
        comment: 'ada@laptop',
        publicKey: ED25519,
        keyId: 'key-1',
        keyName: 'ada-laptop',
      };
      const set = calls.setKeys.filter((c) => c['user'] === req.user).at(-1);
      const keyIds = (set?.['keyIds'] as string[] | undefined) ?? ['key-1'];
      return {
        managed: [managed],
        foreign: [
          {
            fingerprint: 'SHA256:legacy0000000000000000000000000000000000000',
            type: 'ssh-rsa',
            comment: 'old@admin',
          },
        ],
        desired: keyIds.map((id) => {
          const k = keys.find((x) => x['id'] === id)!;
          return {
            key: {
              fingerprint: k['fingerprint'],
              type: k['type'],
              comment: k['comment'],
              publicKey: k['publicKey'],
              keyId: k['id'],
              keyName: k['name'],
            },
            sources: ['KEY_SOURCE_SERVER'],
          };
        }),
        inSync: keyIds.length === 1,
        lastSyncedAt: '2026-12-06T09:00:00Z',
      };
    },
    'AccountService/SetAuthorizedKeys': (body) => {
      calls.setKeys.push(body as Json);
      return { desired: [], applied: true };
    },

    'SSHKeyLibraryService/ListKeys': () => ({ keys }),
    'SSHKeyLibraryService/CreateKey': (body) => {
      const req = body as Json;
      calls.createKey.push(req);
      const key = {
        id: `key-${keys.length + 1}`,
        name: req['name'],
        ownerUserId: req['ownerUserId'],
        ownerUsername: req['ownerUserId'] ? 'ada' : '',
        type: 'ssh-ed25519',
        publicKey: ED25519,
        fingerprint: ED25519_FP,
        comment: req['comment'] || 'bob@desk',
        bits: 256,
        expiresAt: req['expiresAt'],
        assignmentCount: 0,
        createdBy: 'ada',
        createdAt: new Date().toISOString(),
      };
      keys.push(key);
      return { key };
    },
    'SSHKeyLibraryService/ListAssignments': (body) => {
      const req = body as { keyId?: string };
      return { assignments: assignments.filter((a) => !req.keyId || a['keyId'] === req.keyId) };
    },
    'SSHKeyLibraryService/AssignKey': (body) => {
      const req = body as Json;
      calls.assign.push(req);
      const key = keys.find((k) => k['id'] === req['keyId'])!;
      const target = req['target'] as Json;
      const assignment = {
        keyId: key['id'],
        keyName: key['name'],
        fingerprint: key['fingerprint'],
        target,
        targetName: target['serverId'] ? SERVER.name : CLUSTER.name,
        unixUser: req['unixUser'],
        createdBy: 'ada',
        createdAt: new Date().toISOString(),
      };
      assignments.push(assignment);
      return { assignment, jobId: newJob() };
    },
    'SSHKeyLibraryService/UnassignKey': (body) => {
      calls.unassign.push(body as Json);
      return { jobId: newJob() };
    },
    'SSHKeyLibraryService/Sync': (body) => {
      calls.sync.push(body as Json);
      return { jobId: newJob() };
    },
    'UpdateService/GetJob': (body) => ({
      job: {
        id: (body as { jobId: string }).jobId,
        kind: 'accounts.ssh_keys.sync',
        state: 'JOB_STATE_RUNNING',
        targetKind: 'server',
        targetId: 'srv-1',
        createdBy: 'ada',
        createdAt: new Date().toISOString(),
        percent: -1,
      },
    }),
    'UpdateService/WatchJob': (body) =>
      new ConnectStream(jobEvents((body as { jobId: string }).jobId)),
  };
}

/** Logs in through the mocked two-step login and lands on the server overview. */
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
