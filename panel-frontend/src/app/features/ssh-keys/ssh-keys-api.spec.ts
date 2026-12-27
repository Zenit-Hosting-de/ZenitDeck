import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { timestampDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { SSHKeyLibraryService, SSHKeyTargetSchema } from '../../../gen/zenitdeck/api/v1/accounts_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import {
  fromTargetMessage,
  SshKeysApi,
  toTargetMessage,
} from './ssh-keys-api';
import { DEFAULT_SSH_KEYS_SETTINGS, SSH_KEYS_SETTINGS } from './ssh-keys-settings';
import { testAssignment, testKey } from './testing';

describe('target message conversions', () => {
  it('converts server and cluster targets to and from proto messages', () => {
    const serverMsg = toTargetMessage({ kind: 'server', id: 'srv-1' });
    expect(serverMsg.target).toEqual({ case: 'serverId', value: 'srv-1' });
    expect(fromTargetMessage(serverMsg)).toEqual({ kind: 'server', id: 'srv-1' });

    const clusterMsg = toTargetMessage({ kind: 'cluster', id: 'cls-9' });
    expect(clusterMsg.target).toEqual({ case: 'logicalClusterId', value: 'cls-9' });
    expect(fromTargetMessage(clusterMsg)).toEqual({ kind: 'cluster', id: 'cls-9' });
  });

  it('returns undefined when target message or oneof case is unset', () => {
    expect(fromTargetMessage(undefined)).toBeUndefined();
    expect(fromTargetMessage(create(SSHKeyTargetSchema, {}))).toBeUndefined();
  });
});

describe('SshKeysApi', () => {
  function setup(handlers: Record<string, unknown>) {
    const transport = createRouterTransport((router) =>
      router.service(
        SSHKeyLibraryService,
        handlers as Parameters<typeof router.service<typeof SSHKeyLibraryService>>[1],
      ),
    );
    TestBed.configureTestingModule({
      providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
    });
    return TestBed.inject(SshKeysApi);
  }

  it('lists keys with includeExpired and forwards AbortSignal', async () => {
    const seen: { includeExpired: boolean; ownerUserId: string; aborted: boolean }[] = [];
    const expected = [testKey({ id: 'k1' })];
    const api = setup({
      listKeys: (req: { includeExpired: boolean; ownerUserId: string }, ctx: { signal: AbortSignal }) => {
        seen.push({
          includeExpired: req.includeExpired,
          ownerUserId: req.ownerUserId,
          aborted: ctx.signal.aborted,
        });
        return { keys: expected };
      },
    });
    const controller = new AbortController();

    expect(await api.listKeys(true, controller.signal)).toEqual(expected);
    expect(await api.listKeys(false)).toEqual(expected);
    expect(seen).toEqual([
      { includeExpired: true, ownerUserId: '', aborted: false },
      { includeExpired: false, ownerUserId: '', aborted: false },
    ]);

    controller.abort();
    await expect(api.listKeys(false, controller.signal)).rejects.toThrow();
  });

  it('creates a key with and without expiresAt', async () => {
    const expiresAt = new Date('2027-06-30T23:59:59.000Z');
    const captured: {
      name: string;
      ownerUserId: string;
      publicKey: string;
      comment: string;
      expiresAt: Date | undefined;
    }[] = [];
    const created = testKey({ id: 'k-new', name: 'laptop' });
    const api = setup({
      createKey: (req: {
        name: string;
        ownerUserId: string;
        publicKey: string;
        comment: string;
        expiresAt?: Parameters<typeof timestampDate>[0];
      }) => {
        captured.push({
          name: req.name,
          ownerUserId: req.ownerUserId,
          publicKey: req.publicKey,
          comment: req.comment,
          expiresAt: req.expiresAt ? timestampDate(req.expiresAt) : undefined,
        });
        return req.name === 'laptop' ? { key: created } : {};
      },
    });

    expect(
      await api.createKey({
        name: 'laptop',
        ownerUserId: 'u1',
        publicKey: 'ssh-ed25519 AAAA',
        comment: 'work',
        expiresAt,
      }),
    ).toEqual(created);

    expect(
      await api.createKey({
        name: 'no-exp',
        ownerUserId: '',
        publicKey: 'ssh-ed25519 BBBB',
        comment: '',
      }),
    ).toBeUndefined();

    expect(captured).toEqual([
      {
        name: 'laptop',
        ownerUserId: 'u1',
        publicKey: 'ssh-ed25519 AAAA',
        comment: 'work',
        expiresAt,
      },
      {
        name: 'no-exp',
        ownerUserId: '',
        publicKey: 'ssh-ed25519 BBBB',
        comment: '',
        expiresAt: undefined,
      },
    ]);
  });

  it('deletes a key with noSync=false and returns job ids', async () => {
    const seen: { id: string; noSync: boolean }[] = [];
    const api = setup({
      deleteKey: (req: { id: string; noSync: boolean }) => {
        seen.push({ id: req.id, noSync: req.noSync });
        return { jobIds: ['job-1', 'job-2'] };
      },
    });

    expect(await api.deleteKey('k1')).toEqual(['job-1', 'job-2']);
    expect(seen).toEqual([{ id: 'k1', noSync: false }]);
  });

  it('lists assignments filtered by keyId and forwards AbortSignal', async () => {
    const seen: { keyId: string; unixUser: string; aborted: boolean }[] = [];
    const expected = [testAssignment()];
    const api = setup({
      listAssignments: (
        req: { keyId: string; unixUser: string },
        ctx: { signal: AbortSignal },
      ) => {
        seen.push({ keyId: req.keyId, unixUser: req.unixUser, aborted: ctx.signal.aborted });
        return { assignments: expected };
      },
    });
    const controller = new AbortController();

    expect(await api.listAssignments('key-1', controller.signal)).toEqual(expected);
    expect(seen).toEqual([{ keyId: 'key-1', unixUser: '', aborted: false }]);

    controller.abort();
    await expect(api.listAssignments('', controller.signal)).rejects.toThrow();
  });

  it('assigns and unassigns keys on server and cluster targets with noSync=false', async () => {
    const seen: {
      op: string;
      keyId: string;
      target: ReturnType<typeof fromTargetMessage>;
      unixUser: string;
      noSync: boolean;
    }[] = [];
    const api = setup({
      assignKey: (req: {
        keyId: string;
        target?: Parameters<typeof fromTargetMessage>[0];
        unixUser: string;
        noSync: boolean;
      }) => {
        seen.push({
          op: 'assign',
          keyId: req.keyId,
          target: fromTargetMessage(req.target),
          unixUser: req.unixUser,
          noSync: req.noSync,
        });
        return { jobId: 'job-a' };
      },
      unassignKey: (req: {
        keyId: string;
        target?: Parameters<typeof fromTargetMessage>[0];
        unixUser: string;
        noSync: boolean;
      }) => {
        seen.push({
          op: 'unassign',
          keyId: req.keyId,
          target: fromTargetMessage(req.target),
          unixUser: req.unixUser,
          noSync: req.noSync,
        });
        return { jobId: 'job-u' };
      },
    });

    expect(
      await api.assignKey({
        keyId: 'k1',
        target: { kind: 'server', id: 'srv-1' },
        unixUser: 'deploy',
      }),
    ).toBe('job-a');
    expect(
      await api.unassignKey({
        keyId: 'k1',
        target: { kind: 'cluster', id: 'c1' },
        unixUser: 'ops',
      }),
    ).toBe('job-u');

    expect(seen).toEqual([
      {
        op: 'assign',
        keyId: 'k1',
        target: { kind: 'server', id: 'srv-1' },
        unixUser: 'deploy',
        noSync: false,
      },
      {
        op: 'unassign',
        keyId: 'k1',
        target: { kind: 'cluster', id: 'c1' },
        unixUser: 'ops',
        noSync: false,
      },
    ]);
  });

  it('syncs a target with optional unixUsers list', async () => {
    const seen: { target: ReturnType<typeof fromTargetMessage>; unixUsers: string[] }[] = [];
    const api = setup({
      sync: (req: { target?: Parameters<typeof fromTargetMessage>[0]; unixUsers: string[] }) => {
        seen.push({ target: fromTargetMessage(req.target), unixUsers: req.unixUsers });
        return { jobId: 'job-s' };
      },
    });

    expect(await api.sync({ kind: 'cluster', id: 'c1' }, ['deploy', 'ops'])).toBe('job-s');
    expect(await api.sync({ kind: 'server', id: 'srv-1' })).toBe('job-s');
    expect(seen).toEqual([
      { target: { kind: 'cluster', id: 'c1' }, unixUsers: ['deploy', 'ops'] },
      { target: { kind: 'server', id: 'srv-1' }, unixUsers: [] },
    ]);
  });

  it('propagates ConnectError failures from sync', async () => {
    const api = setup({
      sync: () => {
        throw new ConnectError('fresh second factor required', Code.PermissionDenied);
      },
    });

    await expect(api.sync({ kind: 'server', id: 'srv-1' }, ['deploy'])).rejects.toMatchObject({
      code: Code.PermissionDenied,
    });
  });

  it('provides valid default SSH_KEYS_SETTINGS', () => {
    TestBed.configureTestingModule({});
    const settings = TestBed.inject(SSH_KEYS_SETTINGS);
    expect(settings).toBe(DEFAULT_SSH_KEYS_SETTINGS);
    expect(() => new RegExp(settings.namePattern)).not.toThrow();
    expect(() => new RegExp(settings.unixUserPattern)).not.toThrow();
    expect(settings.allowedKeyTypes.length).toBeGreaterThan(0);
    expect(settings.minRsaBits).toBeGreaterThanOrEqual(2048);
  });
});
