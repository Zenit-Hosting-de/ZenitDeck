import { TestBed } from '@angular/core/testing';
import { createRouterTransport } from '@connectrpc/connect';
import {
  K8sResourceService,
  K8sWatchEventType,
  type ApplyK8sResourceRequest,
  type CreateK8sExecTicketRequest,
  type DeleteK8sResourceRequest,
  type GetK8sPodLogsRequest,
  type GetK8sResourceRequest,
  type ListK8sAPIResourcesRequest,
  type ListK8sEventsRequest,
  type ListK8sResourcesRequest,
  type RestartK8sWorkloadRequest,
  type RevealK8sSecretRequest,
  type ScaleK8sResourceRequest,
  type WatchK8sResourcesRequest,
} from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { K8sExplorerApi, type Gvr, type ObjectRef } from './k8s-explorer-api';

const PODS: Gvr = { group: '', version: 'v1', resource: 'pods' };
const DEPLOYMENTS: Gvr = { group: 'apps', version: 'v1', resource: 'deployments' };
const POD_REF: ObjectRef = { gvr: PODS, namespace: 'default', name: 'web-1' };
const DEPLOY_REF: ObjectRef = { gvr: DEPLOYMENTS, namespace: 'prod', name: 'api' };

function setup() {
  const seen: {
    apiResources?: { req: ListK8sAPIResourcesRequest; signal: AbortSignal };
    list?: { req: ListK8sResourcesRequest; signal: AbortSignal };
    get?: { req: GetK8sResourceRequest; signal: AbortSignal };
    watch?: { req: WatchK8sResourcesRequest; signal: AbortSignal };
    apply?: ApplyK8sResourceRequest;
    delete?: DeleteK8sResourceRequest;
    scale?: ScaleK8sResourceRequest;
    restart?: RestartK8sWorkloadRequest;
    logs?: { req: GetK8sPodLogsRequest; signal: AbortSignal };
    reveal?: RevealK8sSecretRequest;
    events?: { req: ListK8sEventsRequest; signal: AbortSignal };
    execTicket?: { req: CreateK8sExecTicketRequest; signal: AbortSignal };
  } = {};

  const transport = createRouterTransport((router) =>
    router.service(K8sResourceService, {
      listAPIResources: (req, ctx) => {
        seen.apiResources = { req, signal: ctx.signal };
        return { resources: [], failedGroups: ['metrics.k8s.io/v1beta1'] };
      },
      listResources: (req, ctx) => {
        seen.list = { req, signal: ctx.signal };
        return { items: [{ name: 'web-1', namespace: 'default' }], continueToken: 'tok' };
      },
      getResource: (req, ctx) => {
        seen.get = { req, signal: ctx.signal };
        return { kind: 'Pod', yaml: 'kind: Pod\n', resourceVersion: '7' };
      },
      async *watchResources(req, ctx) {
        seen.watch = { req, signal: ctx.signal };
        yield { type: K8sWatchEventType.ADDED, name: 'web-1', namespace: 'default' };
        yield { type: K8sWatchEventType.SYNCED };
      },
      applyResource: (req) => {
        seen.apply = req;
        return { results: [{ kind: 'Pod', name: 'web-1', error: '' }] };
      },
      deleteResource: (req) => {
        seen.delete = req;
        return {};
      },
      scaleResource: (req) => {
        seen.scale = req;
        return { replicas: req.replicas };
      },
      restartWorkload: (req) => {
        seen.restart = req;
        return {};
      },
      async *getPodLogs(req, ctx) {
        seen.logs = { req, signal: ctx.signal };
        yield { data: 'line-1\n', truncated: false };
        yield { data: 'line-2\n', truncated: true };
      },
      revealSecret: (req) => {
        seen.reveal = req;
        return { isUtf8: true, value: 'secret-val', valueBase64: '' };
      },
      listEvents: (req, ctx) => {
        seen.events = { req, signal: ctx.signal };
        return { events: [{ type: 'Normal', reason: 'Scheduled', message: 'ok', count: 1 }] };
      },
      createExecTicket: (req, ctx) => {
        seen.execTicket = { req, signal: ctx.signal };
        return { ticket: 't-123', websocketPath: '/ws/exec' };
      },
    }),
  );

  TestBed.configureTestingModule({
    providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
  });
  return { api: TestBed.inject(K8sExplorerApi), seen };
}

describe('K8sExplorerApi', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('forwards apiResources defaults, refresh flag, and abort signal', async () => {
    const { api, seen } = setup();
    const res1 = await api.apiResources('k1');
    expect(seen.apiResources?.req).toMatchObject({ clusterId: 'k1', refresh: false });
    expect(res1.failedGroups).toEqual(['metrics.k8s.io/v1beta1']);

    const ac = new AbortController();
    await api.apiResources('k2', true, ac.signal);
    expect(seen.apiResources?.req).toMatchObject({ clusterId: 'k2', refresh: true });
    expect(seen.apiResources?.signal).toBeInstanceOf(AbortSignal);
  });

  it('forwards list defaults, explicit options, and clones gvr', async () => {
    const { api, seen } = setup();
    const gvr = { ...PODS };
    const res = await api.list('k1', gvr, { namespace: 'default' });
    gvr.resource = 'mutated';
    expect(seen.list?.req).toMatchObject({
      clusterId: 'k1',
      gvr: PODS,
      namespace: 'default',
      labelSelector: '',
      limit: 0,
      continueToken: '',
    });
    expect(res.continueToken).toBe('tok');

    const ac = new AbortController();
    await api.list(
      'k1',
      DEPLOYMENTS,
      { namespace: '', labelSelector: 'app=api', limit: 100, continueToken: 'c1' },
      ac.signal,
    );
    expect(seen.list?.req).toMatchObject({
      clusterId: 'k1',
      gvr: DEPLOYMENTS,
      namespace: '',
      labelSelector: 'app=api',
      limit: 100,
      continueToken: 'c1',
    });
  });

  it('forwards get request and returns response', async () => {
    const { api, seen } = setup();
    const res = await api.get('k1', POD_REF, new AbortController().signal);
    expect(seen.get?.req).toMatchObject({
      clusterId: 'k1',
      gvr: PODS,
      namespace: 'default',
      name: 'web-1',
    });
    expect(res.kind).toBe('Pod');
    expect(res.resourceVersion).toBe('7');
  });

  it('streams watch events with filter parameters', async () => {
    const { api, seen } = setup();
    const events = [];
    for await (const ev of api.watch('k1', PODS, 'default', 'app=web', new AbortController().signal)) {
      events.push(ev.type);
    }
    expect(seen.watch?.req).toMatchObject({
      clusterId: 'k1',
      gvr: PODS,
      namespace: 'default',
      labelSelector: 'app=web',
    });
    expect(events).toEqual([K8sWatchEventType.ADDED, K8sWatchEventType.SYNCED]);
  });

  it('forwards apply dryRun and force flags', async () => {
    const { api, seen } = setup();
    await api.apply('k1', 'kind: Pod\n', 'default', true);
    expect(seen.apply).toMatchObject({
      clusterId: 'k1',
      yaml: 'kind: Pod\n',
      namespace: 'default',
      dryRun: true,
      force: false,
    });

    await api.apply('k1', 'kind: Pod\n', 'prod', false, true);
    expect(seen.apply).toMatchObject({
      clusterId: 'k1',
      namespace: 'prod',
      dryRun: false,
      force: true,
    });
  });

  it('sends delete with confirmName, dryRun false, and -1n grace period', async () => {
    const { api, seen } = setup();
    await api.delete('k1', POD_REF, 'web-1');
    expect(seen.delete).toMatchObject({
      clusterId: 'k1',
      gvr: PODS,
      namespace: 'default',
      name: 'web-1',
      confirmName: 'web-1',
      dryRun: false,
      gracePeriodSeconds: -1n,
    });
  });

  it('sends scale with dryRun false and returns updated replicas', async () => {
    const { api, seen } = setup();
    const replicas = await api.scale('k1', DEPLOY_REF, 5);
    expect(replicas).toBe(5);
    expect(seen.scale).toMatchObject({
      clusterId: 'k1',
      gvr: DEPLOYMENTS,
      namespace: 'prod',
      name: 'api',
      replicas: 5,
      dryRun: false,
    });
  });

  it('sends restart with dryRun false', async () => {
    const { api, seen } = setup();
    await api.restart('k1', DEPLOY_REF);
    expect(seen.restart).toMatchObject({
      clusterId: 'k1',
      gvr: DEPLOYMENTS,
      namespace: 'prod',
      name: 'api',
      dryRun: false,
    });
  });

  it('streams pod logs with sinceSeconds 0 and option flags', async () => {
    const { api, seen } = setup();
    const chunks = [];
    for await (const chunk of api.logs(
      'k1',
      {
        namespace: 'default',
        pod: 'web-1',
        container: 'app',
        follow: true,
        tailLines: 200,
        timestamps: true,
        previous: false,
      },
      new AbortController().signal,
    )) {
      chunks.push({ data: chunk.data, truncated: chunk.truncated });
    }
    expect(seen.logs?.req).toMatchObject({
      clusterId: 'k1',
      namespace: 'default',
      pod: 'web-1',
      container: 'app',
      follow: true,
      tailLines: 200,
      sinceSeconds: 0,
      timestamps: true,
      previous: false,
    });
    expect(chunks).toEqual([
      { data: 'line-1\n', truncated: false },
      { data: 'line-2\n', truncated: true },
    ]);
  });

  it('forwards revealSecret arguments and returns secret value', async () => {
    const { api, seen } = setup();
    const res = await api.reveal('k1', 'default', 'db-creds', 'password');
    expect(seen.reveal).toMatchObject({
      clusterId: 'k1',
      namespace: 'default',
      name: 'db-creds',
      key: 'password',
    });
    expect(res.value).toBe('secret-val');
  });

  it('unwraps events array from listEvents', async () => {
    const { api, seen } = setup();
    const events = await api.events(
      'k1',
      { namespace: 'default', kind: 'Pod', name: 'web-1', uid: 'u1' },
      new AbortController().signal,
    );
    expect(seen.events?.req).toMatchObject({
      clusterId: 'k1',
      namespace: 'default',
      kind: 'Pod',
      name: 'web-1',
      uid: 'u1',
    });
    expect(events).toHaveLength(1);
    expect(events[0].reason).toBe('Scheduled');
  });

  it('clones command array and forwards exec ticket dimensions', async () => {
    const { api, seen } = setup();
    const command = ['/bin/sh', '-l'];
    const res = await api.execTicket(
      'k1',
      { namespace: 'default', pod: 'web-1', container: 'app', command },
      120,
      40,
      new AbortController().signal,
    );
    command.push('mutated');
    expect(seen.execTicket?.req).toMatchObject({
      clusterId: 'k1',
      namespace: 'default',
      pod: 'web-1',
      container: 'app',
      command: ['/bin/sh', '-l'],
      cols: 120,
      rows: 40,
    });
    expect(res.ticket).toBe('t-123');
    expect(res.websocketPath).toBe('/ws/exec');
  });
});
