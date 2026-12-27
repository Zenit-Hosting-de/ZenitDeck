import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  ComposeDeploymentSchema,
  ComposeService,
  ComposeStackSchema,
  ContainerSchema,
  type ComposePsRequest,
  type CreateComposeStackRequest,
  type DeleteComposeStackRequest,
  type DeployComposeStackRequest,
  type GetComposeStackRequest,
  type ListComposeDeploymentsRequest,
  type StopComposeStackRequest,
  type UpdateComposeStackRequest,
} from '../../../gen/zenitdeck/api/v1/containers_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { ComposeApi } from './compose-api';

function setup(handlers: Parameters<typeof createRouterTransport>[0]) {
  TestBed.configureTestingModule({
    providers: [{ provide: CONNECT_TRANSPORT, useValue: createRouterTransport(handlers) }],
  });
  return TestBed.inject(ComposeApi);
}

describe('ComposeApi', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('listStacks returns stacks from ComposeService', async () => {
    const stack = create(ComposeStackSchema, { id: 's1', name: 'web', version: 2 });
    const api = setup((router) =>
      router.service(ComposeService, {
        listStacks: () => ({ stacks: [stack] }),
      }),
    );

    const res = await api.listStacks();
    expect(res).toEqual([stack]);
  });

  it('getStack passes id and returns full response', async () => {
    let seen: GetComposeStackRequest | undefined;
    const stack = create(ComposeStackSchema, { id: 's1', name: 'web', version: 3 });
    const deployment = create(ComposeDeploymentSchema, {
      id: 'd1',
      stackId: 's1',
      serverId: 'srv-1',
      state: 'deployed',
    });
    const api = setup((router) =>
      router.service(ComposeService, {
        getStack: (req) => {
          seen = req;
          return { stack, deployments: [deployment] };
        },
      }),
    );

    const res = await api.getStack('s1');
    expect(seen?.id).toBe('s1');
    expect(res.stack).toEqual(stack);
    expect(res.deployments).toEqual([deployment]);
  });

  it('createStack clones mutable inputs and returns created stack', async () => {
    let seen: CreateComposeStackRequest | undefined;
    const created = create(ComposeStackSchema, { id: 's2', name: 'api', version: 1 });
    const api = setup((router) =>
      router.service(ComposeService, {
        createStack: (req) => {
          seen = req;
          return { stack: created };
        },
      }),
    );

    const env: Record<string, string> = { FOO: 'bar' };
    const targetServerIds = ['srv-1', 'srv-2'];
    const res = await api.createStack({
      name: 'api',
      description: 'API stack',
      composeYaml: 'services: {}',
      env,
      targetServerIds,
      allowPrivileged: true,
    });

    expect(res).toEqual(created);
    expect(seen).toMatchObject({
      name: 'api',
      description: 'API stack',
      composeYaml: 'services: {}',
      env: { FOO: 'bar' },
      targetServerIds: ['srv-1', 'srv-2'],
      allowPrivileged: true,
    });
    expect(seen?.env).not.toBe(env);
    expect(seen?.targetServerIds).not.toBe(targetServerIds);
  });

  it('createStack returns undefined when response omits stack', async () => {
    const api = setup((router) =>
      router.service(ComposeService, {
        createStack: () => ({}),
      }),
    );

    const res = await api.createStack({
      name: 'empty',
      description: '',
      composeYaml: 'services: {}',
      env: {},
      targetServerIds: [],
      allowPrivileged: false,
    });
    expect(res).toBeUndefined();
  });

  it('updateStack clones mutable inputs and sends expectedVersion and removeEnvKeys', async () => {
    let seen: UpdateComposeStackRequest | undefined;
    const updated = create(ComposeStackSchema, { id: 's1', name: 'web', version: 4 });
    const api = setup((router) =>
      router.service(ComposeService, {
        updateStack: (req) => {
          seen = req;
          return { stack: updated };
        },
      }),
    );

    const env = { KEY: 'val' };
    const removeEnvKeys = ['OLD'];
    const targetServerIds = ['srv-2'];
    const res = await api.updateStack({
      id: 's1',
      expectedVersion: 3,
      description: 'Updated',
      composeYaml: 'services:\n  web:\n    image: nginx',
      env,
      removeEnvKeys,
      targetServerIds,
      allowPrivileged: false,
    });

    expect(res).toEqual(updated);
    expect(seen).toMatchObject({
      id: 's1',
      expectedVersion: 3,
      description: 'Updated',
      composeYaml: 'services:\n  web:\n    image: nginx',
      env: { KEY: 'val' },
      removeEnvKeys: ['OLD'],
      targetServerIds: ['srv-2'],
      allowPrivileged: false,
    });
    expect(seen?.env).not.toBe(env);
    expect(seen?.removeEnvKeys).not.toBe(removeEnvKeys);
    expect(seen?.targetServerIds).not.toBe(targetServerIds);
  });

  it('deleteStack forwards id and confirmName', async () => {
    let seen: DeleteComposeStackRequest | undefined;
    const api = setup((router) =>
      router.service(ComposeService, {
        deleteStack: (req) => {
          seen = req;
          return {};
        },
      }),
    );

    await api.deleteStack('s1', 'web');
    expect(seen).toMatchObject({ id: 's1', confirmName: 'web' });
  });

  it('deploy clones serverIds and forwards pull and allowPrivileged', async () => {
    let seen: DeployComposeStackRequest | undefined;
    const deployment = create(ComposeDeploymentSchema, { id: 'd1', stackId: 's1', serverId: 'srv-1' });
    const api = setup((router) =>
      router.service(ComposeService, {
        deployStack: (req) => {
          seen = req;
          return { jobIds: ['job-1'], deployments: [deployment] };
        },
      }),
    );

    const serverIds = ['srv-1', 'srv-2'];
    const res = await api.deploy('s1', serverIds, true, true);
    expect(res.jobIds).toEqual(['job-1']);
    expect(res.deployments).toEqual([deployment]);
    expect(seen).toMatchObject({
      id: 's1',
      serverIds: ['srv-1', 'srv-2'],
      pull: true,
      allowPrivileged: true,
    });
    expect(seen?.serverIds).not.toBe(serverIds);
  });

  it('stop defaults removeVolumes to false and forwards explicit true', async () => {
    const calls: StopComposeStackRequest[] = [];
    const api = setup((router) =>
      router.service(ComposeService, {
        stopStack: (req) => {
          calls.push(req);
          return { output: 'stopped' };
        },
      }),
    );

    expect((await api.stop('s1', 'srv-1')).output).toBe('stopped');
    await api.stop('s1', 'srv-2', true);
    expect(calls.map((c) => ({ id: c.id, serverId: c.serverId, removeVolumes: c.removeVolumes }))).toEqual([
      { id: 's1', serverId: 'srv-1', removeVolumes: false },
      { id: 's1', serverId: 'srv-2', removeVolumes: true },
    ]);
  });

  it('listDeployments defaults missing filter fields to empty strings', async () => {
    const calls: ListComposeDeploymentsRequest[] = [];
    const deployment = create(ComposeDeploymentSchema, { id: 'd1', stackId: 's1', serverId: 'srv-1' });
    const api = setup((router) =>
      router.service(ComposeService, {
        listDeployments: (req) => {
          calls.push(req);
          return { deployments: [deployment] };
        },
      }),
    );

    expect(await api.listDeployments()).toEqual([deployment]);
    expect(await api.listDeployments({ stackId: 's1', serverId: 'srv-2' })).toEqual([deployment]);
    expect(calls.map((c) => ({ stackId: c.stackId, serverId: c.serverId }))).toEqual([
      { stackId: '', serverId: '' },
      { stackId: 's1', serverId: 'srv-2' },
    ]);
  });

  it('ps forwards id and serverId and returns containers', async () => {
    let seen: ComposePsRequest | undefined;
    const container = create(ContainerSchema, { id: 'c1', name: 'web-1', state: 'running' });
    const api = setup((router) =>
      router.service(ComposeService, {
        composePs: (req) => {
          seen = req;
          return { containers: [container] };
        },
      }),
    );

    expect(await api.ps('s1', 'srv-1')).toEqual([container]);
    expect(seen).toMatchObject({ id: 's1', serverId: 'srv-1' });
  });

  it('propagates ConnectError and honors aborted signals', async () => {
    const api = setup((router) =>
      router.service(ComposeService, {
        listStacks: () => {
          throw new ConnectError('denied', Code.PermissionDenied);
        },
      }),
    );

    await expect(api.listStacks()).rejects.toMatchObject({
      code: Code.PermissionDenied,
      rawMessage: 'denied',
    });

    const controller = new AbortController();
    controller.abort();
    await expect(api.listStacks(controller.signal)).rejects.toThrow();
  });
});
