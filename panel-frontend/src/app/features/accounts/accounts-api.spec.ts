import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { AccountService, KeySource, SudoMode } from '../../../gen/zenitdeck/api/v1/accounts_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { AccountsApi } from './accounts-api';
import { testAuthorizedKey, testDesired, testGroup, testKeysResponse, testUser } from './testing';

describe('AccountsApi', () => {
  const calls: Record<string, unknown>[] = [];
  let failWith: ConnectError | undefined;
  let receivedSignal: AbortSignal | undefined;

  beforeEach(() => {
    calls.length = 0;
    failWith = undefined;
    receivedSignal = undefined;

    const transport = createRouterTransport((router) =>
      router.service(AccountService, {
        listServerUsers: (req, ctx) => {
          receivedSignal = ctx.signal;
          calls.push({ op: 'listUsers', serverId: req.serverId, includeSystem: req.includeSystem });
          if (failWith) {
            throw failWith;
          }
          return { users: [testUser({ name: 'ada', uid: 1000 })] };
        },
        listServerGroups: (req, ctx) => {
          receivedSignal = ctx.signal;
          calls.push({ op: 'listGroups', serverId: req.serverId, includeSystem: req.includeSystem });
          if (failWith) {
            throw failWith;
          }
          return { groups: [testGroup('docker', 998, true)] };
        },
        createServerUser: (req) => {
          calls.push({
            op: 'createUser',
            serverId: req.serverId,
            name: req.name,
            uid: req.uid,
            shell: req.shell,
            comment: req.comment,
            groups: req.groups,
            createHome: req.createHome,
            sudo: req.sudo,
          });
          if (failWith) {
            throw failWith;
          }
          return { user: testUser({ name: req.name, uid: req.uid ?? 1005 }) };
        },
        modifyServerUser: (req) => {
          calls.push({
            op: 'modifyUser',
            serverId: req.serverId,
            name: req.name,
            shell: req.shell,
            comment: req.comment,
            locked: req.locked,
            addGroups: req.addGroups,
            removeGroups: req.removeGroups,
          });
          if (failWith) {
            throw failWith;
          }
          return { user: testUser({ name: req.name, locked: req.locked ?? false }) };
        },
        deleteServerUser: (req) => {
          calls.push({
            op: 'deleteUser',
            serverId: req.serverId,
            name: req.name,
            confirmName: req.confirmName,
            removeHome: req.removeHome,
          });
          if (failWith) {
            throw failWith;
          }
          return {};
        },
        setServerSudo: (req) => {
          calls.push({
            op: 'setSudo',
            serverId: req.serverId,
            name: req.name,
            mode: req.mode,
          });
          if (failWith) {
            throw failWith;
          }
          return { mode: req.mode };
        },
        listAuthorizedKeys: (req, ctx) => {
          receivedSignal = ctx.signal;
          calls.push({ op: 'listAuthorizedKeys', serverId: req.serverId, user: req.user });
          if (failWith) {
            throw failWith;
          }
          return testKeysResponse({
            desired: [testDesired(testAuthorizedKey(), [KeySource.SERVER])],
            managed: [testAuthorizedKey()],
            inSync: true,
          });
        },
        setAuthorizedKeys: (req) => {
          calls.push({
            op: 'setAuthorizedKeys',
            serverId: req.serverId,
            user: req.user,
            keyIds: req.keyIds,
            inlineKeys: req.inlineKeys,
          });
          if (failWith) {
            throw failWith;
          }
          return { desired: [], applied: true, error: '' };
        },
      }),
    );

    TestBed.configureTestingModule({
      providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
    });
  });

  it('lists users and groups with includeSystem and abort signal', async () => {
    const api = TestBed.inject(AccountsApi);
    const controller = new AbortController();

    const users = await api.listUsers('srv-1', true, controller.signal);
    expect(users.map((u) => u.name)).toEqual(['ada']);
    expect(receivedSignal).toBeDefined();

    const groups = await api.listGroups('srv-1', false, controller.signal);
    expect(groups.map((g) => g.name)).toEqual(['docker']);

    expect(calls).toEqual([
      { op: 'listUsers', serverId: 'srv-1', includeSystem: true },
      { op: 'listGroups', serverId: 'srv-1', includeSystem: false },
    ]);
  });

  it('creates a user with explicit and automatic uid', async () => {
    const api = TestBed.inject(AccountsApi);
    const groups = ['docker', 'sudo'];

    const withUid = await api.createUser('srv-1', {
      name: 'bob',
      uid: 1500,
      shell: '/bin/zsh',
      comment: 'Bob Builder',
      groups,
      createHome: true,
      sudo: SudoMode.PASSWORD,
    });
    const autoUid = await api.createUser('srv-1', {
      name: 'carol',
      shell: '',
      comment: '',
      groups: [],
      createHome: false,
      sudo: SudoMode.NONE,
    });

    expect(withUid?.name).toBe('bob');
    expect(withUid?.uid).toBe(1500);
    expect(autoUid?.name).toBe('carol');
    expect(calls).toEqual([
      {
        op: 'createUser',
        serverId: 'srv-1',
        name: 'bob',
        uid: 1500,
        shell: '/bin/zsh',
        comment: 'Bob Builder',
        groups: ['docker', 'sudo'],
        createHome: true,
        sudo: SudoMode.PASSWORD,
      },
      {
        op: 'createUser',
        serverId: 'srv-1',
        name: 'carol',
        uid: undefined,
        shell: '',
        comment: '',
        groups: [],
        createHome: false,
        sudo: SudoMode.NONE,
      },
    ]);
  });

  it('modifies a user leaving unset fields undefined', async () => {
    const api = TestBed.inject(AccountsApi);
    const updated = await api.modifyUser('srv-1', {
      name: 'deploy',
      locked: true,
      addGroups: ['sudo'],
      removeGroups: ['adm'],
    });
    expect(updated?.locked).toBe(true);
    expect(calls).toEqual([
      {
        op: 'modifyUser',
        serverId: 'srv-1',
        name: 'deploy',
        shell: undefined,
        comment: undefined,
        locked: true,
        addGroups: ['sudo'],
        removeGroups: ['adm'],
      },
    ]);
  });

  it('deletes a user and sets sudo mode', async () => {
    const api = TestBed.inject(AccountsApi);
    await api.deleteUser('srv-1', 'deploy', 'deploy', true);
    const mode = await api.setSudo('srv-1', 'ada', SudoMode.NOPASSWD);

    expect(mode).toBe(SudoMode.NOPASSWD);
    expect(calls).toEqual([
      {
        op: 'deleteUser',
        serverId: 'srv-1',
        name: 'deploy',
        confirmName: 'deploy',
        removeHome: true,
      },
      {
        op: 'setSudo',
        serverId: 'srv-1',
        name: 'ada',
        mode: SudoMode.NOPASSWD,
      },
    ]);
  });

  it('lists and sets authorized keys', async () => {
    const api = TestBed.inject(AccountsApi);
    const controller = new AbortController();

    const list = await api.listAuthorizedKeys('srv-1', 'deploy', controller.signal);
    expect(list.inSync).toBe(true);
    expect(list.managed).toHaveLength(1);
    expect(receivedSignal).toBeDefined();

    const res = await api.setAuthorizedKeys('srv-1', 'deploy', ['k-1', 'k-2'], ['ssh-ed25519 AAAA']);
    expect(res.applied).toBe(true);
    expect(calls).toEqual([
      { op: 'listAuthorizedKeys', serverId: 'srv-1', user: 'deploy' },
      {
        op: 'setAuthorizedKeys',
        serverId: 'srv-1',
        user: 'deploy',
        keyIds: ['k-1', 'k-2'],
        inlineKeys: ['ssh-ed25519 AAAA'],
      },
    ]);
  });

  it('propagates ConnectError from the transport', async () => {
    const api = TestBed.inject(AccountsApi);
    failWith = new ConnectError('fresh second factor required', Code.PermissionDenied);
    await expect(api.deleteUser('srv-1', 'deploy', 'deploy', false)).rejects.toMatchObject({
      code: Code.PermissionDenied,
    });
  });
});
