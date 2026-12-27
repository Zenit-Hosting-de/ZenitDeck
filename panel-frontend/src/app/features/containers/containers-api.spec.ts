import { create } from '@bufbuild/protobuf';
import { TestBed } from '@angular/core/testing';
import { createRouterTransport } from '@connectrpc/connect';
import {
  ContainerDetailsSchema,
  ContainerNetworkSchema,
  ContainerRuntimeInfoSchema,
  ContainerService,
  ContainerStreamKind,
  ContainerVolumeSchema,
} from '../../../gen/zenitdeck/api/v1/containers_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { ContainersApi } from './containers-api';
import { testContainer, testImage } from './testing';

function setup() {
  const calls: { method: string; req: unknown; signal?: AbortSignal }[] = [];
  const sampleContainer = testContainer({ id: 'ctr-1', name: 'web' });
  const sampleImage = testImage();
  const sampleVolume = create(ContainerVolumeSchema, { name: 'data', driver: 'local' });
  const sampleNetwork = create(ContainerNetworkSchema, { id: 'net-1', name: 'app', driver: 'bridge' });
  const sampleDetails = create(ContainerDetailsSchema, { container: sampleContainer });
  const sampleRuntime = create(ContainerRuntimeInfoSchema, { kind: 'docker', version: '27.3.1' });

  const transport = createRouterTransport((router) => {
    router.service(ContainerService, {
      getRuntime: (req, ctx) => {
        calls.push({ method: 'getRuntime', req: { serverId: req.serverId }, signal: ctx.signal });
        return { connected: true, runtime: sampleRuntime };
      },
      listContainers: (req, ctx) => {
        calls.push({
          method: 'listContainers',
          req: { serverId: req.serverId, all: req.all },
          signal: ctx.signal,
        });
        return { containers: [sampleContainer] };
      },
      inspectContainer: (req, ctx) => {
        calls.push({
          method: 'inspectContainer',
          req: { serverId: req.serverId, containerId: req.containerId },
          signal: ctx.signal,
        });
        return { details: sampleDetails };
      },
      startContainer: (req) => {
        calls.push({
          method: 'startContainer',
          req: {
            serverId: req.serverId,
            containerId: req.containerId,
            timeoutSeconds: req.timeoutSeconds,
          },
        });
        return { container: sampleContainer };
      },
      stopContainer: (req) => {
        calls.push({
          method: 'stopContainer',
          req: {
            serverId: req.serverId,
            containerId: req.containerId,
            timeoutSeconds: req.timeoutSeconds,
          },
        });
        return { container: sampleContainer };
      },
      restartContainer: (req) => {
        calls.push({
          method: 'restartContainer',
          req: {
            serverId: req.serverId,
            containerId: req.containerId,
            timeoutSeconds: req.timeoutSeconds,
          },
        });
        return { container: sampleContainer };
      },
      removeContainer: (req) => {
        calls.push({
          method: 'removeContainer',
          req: {
            serverId: req.serverId,
            containerId: req.containerId,
            confirmName: req.confirmName,
            force: req.force,
            removeVolumes: req.removeVolumes,
          },
        });
        return {};
      },
      listImages: (req, ctx) => {
        calls.push({ method: 'listImages', req: { serverId: req.serverId }, signal: ctx.signal });
        return { images: [sampleImage] };
      },
      pullImage: (req) => {
        calls.push({
          method: 'pullImage',
          req: { serverId: req.serverId, reference: req.reference },
        });
        return { output: 'Pulled nginx:1.27' };
      },
      removeImage: (req) => {
        calls.push({
          method: 'removeImage',
          req: { serverId: req.serverId, imageId: req.imageId, force: req.force },
        });
        return {};
      },
      pruneImages: (req) => {
        calls.push({ method: 'pruneImages', req: { serverId: req.serverId, all: req.all } });
        return { deleted: ['img-1'], reclaimedBytes: 1024n };
      },
      listVolumes: (req, ctx) => {
        calls.push({ method: 'listVolumes', req: { serverId: req.serverId }, signal: ctx.signal });
        return { volumes: [sampleVolume] };
      },
      listNetworks: (req, ctx) => {
        calls.push({ method: 'listNetworks', req: { serverId: req.serverId }, signal: ctx.signal });
        return { networks: [sampleNetwork] };
      },
      createContainerStreamTicket: (req, ctx) => {
        calls.push({
          method: 'createContainerStreamTicket',
          req: {
            serverId: req.serverId,
            containerId: req.containerId,
            kind: req.kind,
            tailLines: req.tailLines,
            timestamps: req.timestamps,
            command: req.command,
            user: req.user,
            cols: req.cols,
            rows: req.rows,
          },
          signal: ctx.signal,
        });
        return { ticket: 'tkt-1', path: '/ws/containers/stream' };
      },
    });
  });

  TestBed.configureTestingModule({
    providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
  });

  return {
    api: TestBed.inject(ContainersApi),
    calls,
    sampleContainer,
    sampleImage,
    sampleVolume,
    sampleNetwork,
    sampleDetails,
    sampleRuntime,
  };
}

describe('ContainersApi', () => {
  it('loads runtime, containers, and details', async () => {
    const { api, calls, sampleRuntime, sampleContainer, sampleDetails } = setup();
    const ac = new AbortController();

    expect(await api.getRuntime('srv-1', ac.signal)).toEqual({
      connected: true,
      runtime: sampleRuntime,
    });
    expect(await api.listContainers('srv-1', true, ac.signal)).toEqual([sampleContainer]);
    expect(await api.inspect('srv-1', 'ctr-1', ac.signal)).toEqual(sampleDetails);

    expect(calls.map((c) => [c.method, c.req])).toEqual([
      ['getRuntime', { serverId: 'srv-1' }],
      ['listContainers', { serverId: 'srv-1', all: true }],
      ['inspectContainer', { serverId: 'srv-1', containerId: 'ctr-1' }],
    ]);
    for (const c of calls) {
      expect(c.signal).toBeDefined();
    }
  });

  it('dispatches start, stop, restart with default and explicit timeouts', async () => {
    const { api, calls, sampleContainer } = setup();

    expect(await api.act('srv-1', 'ctr-1', 'start')).toEqual(sampleContainer);
    expect(await api.act('srv-1', 'ctr-1', 'stop', 10)).toEqual(sampleContainer);
    expect(await api.act('srv-1', 'ctr-1', 'restart', 5)).toEqual(sampleContainer);

    expect(calls).toEqual([
      { method: 'startContainer', req: { serverId: 'srv-1', containerId: 'ctr-1', timeoutSeconds: 0 } },
      { method: 'stopContainer', req: { serverId: 'srv-1', containerId: 'ctr-1', timeoutSeconds: 10 } },
      { method: 'restartContainer', req: { serverId: 'srv-1', containerId: 'ctr-1', timeoutSeconds: 5 } },
    ]);
  });

  it('removes containers and manages images, volumes, and networks', async () => {
    const { api, calls, sampleImage, sampleVolume, sampleNetwork } = setup();

    await api.remove('srv-1', 'ctr-1', 'web', true, false);
    expect(await api.listImages('srv-1')).toEqual([sampleImage]);
    expect((await api.pullImage('srv-1', 'nginx:1.27')).output).toBe('Pulled nginx:1.27');
    await api.removeImage('srv-1', 'img-1', true);
    expect(await api.pruneImages('srv-1', true)).toMatchObject({
      deleted: ['img-1'],
      reclaimedBytes: 1024n,
    });
    expect(await api.listVolumes('srv-1')).toEqual([sampleVolume]);
    expect(await api.listNetworks('srv-1')).toEqual([sampleNetwork]);

    expect(calls.map((c) => [c.method, c.req])).toEqual([
      [
        'removeContainer',
        { serverId: 'srv-1', containerId: 'ctr-1', confirmName: 'web', force: true, removeVolumes: false },
      ],
      ['listImages', { serverId: 'srv-1' }],
      ['pullImage', { serverId: 'srv-1', reference: 'nginx:1.27' }],
      ['removeImage', { serverId: 'srv-1', imageId: 'img-1', force: true }],
      ['pruneImages', { serverId: 'srv-1', all: true }],
      ['listVolumes', { serverId: 'srv-1' }],
      ['listNetworks', { serverId: 'srv-1' }],
    ]);
  });

  it('creates log and exec stream tickets and clones the command array', async () => {
    const { api, calls } = setup();
    const command = ['/bin/sh', '-l'];
    const ac = new AbortController();

    const logRes = await api.logTicket('srv-1', 'ctr-1', { tailLines: 200, timestamps: true });
    expect(logRes.ticket).toBe('tkt-1');

    const execRes = await api.execTicket(
      'srv-1',
      'ctr-1',
      { command, user: 'root', cols: 100, rows: 30 },
      ac.signal,
    );
    command.push('mutated');
    expect(execRes.ticket).toBe('tkt-1');

    expect(calls[0]).toMatchObject({
      method: 'createContainerStreamTicket',
      req: {
        serverId: 'srv-1',
        containerId: 'ctr-1',
        kind: ContainerStreamKind.LOGS,
        tailLines: 200,
        timestamps: true,
      },
    });
    expect(calls[1]).toMatchObject({
      method: 'createContainerStreamTicket',
      req: {
        serverId: 'srv-1',
        containerId: 'ctr-1',
        kind: ContainerStreamKind.EXEC,
        command: ['/bin/sh', '-l'],
        user: 'root',
        cols: 100,
        rows: 30,
      },
    });
    expect(calls[1].signal).toBeDefined();
  });
});
