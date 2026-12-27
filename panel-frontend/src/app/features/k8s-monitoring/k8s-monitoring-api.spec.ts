import { TestBed } from '@angular/core/testing';
import { createRouterTransport } from '@connectrpc/connect';
import {
  K8sMetricField,
  K8sMetricScope,
  K8sMonitoringService,
  type GetK8sClusterHealthRequest,
  type ListK8sProblemsRequest,
  type QueryK8sClusterMetricsRequest,
  type WatchK8sClusterHealthRequest,
} from '../../../gen/zenitdeck/api/v1/k8smonitoring_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { K8sMonitoringApi } from './k8s-monitoring-api';
import { testHealth } from './testing';

function setup(opts: { omitHealth?: boolean } = {}) {
  const seen: {
    getHealth?: { req: GetK8sClusterHealthRequest; signal: AbortSignal };
    listProblems?: { req: ListK8sProblemsRequest; signal: AbortSignal };
    queryMetrics?: { req: QueryK8sClusterMetricsRequest; signal: AbortSignal };
    watchHealth?: { req: WatchK8sClusterHealthRequest; signal: AbortSignal };
  } = {};

  const transport = createRouterTransport((router) =>
    router.service(K8sMonitoringService, {
      getClusterHealth: (req, ctx) => {
        seen.getHealth = { req, signal: ctx.signal };
        return opts.omitHealth ? {} : { health: testHealth({ clusterId: req.clusterId }) };
      },
      listProblems: (req, ctx) => {
        seen.listProblems = { req, signal: ctx.signal };
        return { problems: [], truncated: false };
      },
      queryClusterMetrics: (req, ctx) => {
        seen.queryMetrics = { req, signal: ctx.signal };
        return { series: [], stepSeconds: 60 };
      },
      async *watchClusterHealth(req, ctx) {
        seen.watchHealth = { req, signal: ctx.signal };
        yield { health: testHealth({ clusterId: req.clusterId, problemsTotal: 1 }) };
        yield { health: testHealth({ clusterId: req.clusterId, problemsTotal: 0 }) };
      },
    }),
  );

  TestBed.configureTestingModule({
    providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }],
  });
  return { api: TestBed.inject(K8sMonitoringApi), seen };
}

describe('K8sMonitoringApi', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('returns health from getHealth and throws if missing', async () => {
    const { api, seen } = setup();
    const health = await api.getHealth('k1', new AbortController().signal);
    expect(seen.getHealth?.req.clusterId).toBe('k1');
    expect(health.clusterId).toBe('k1');

    TestBed.resetTestingModule();
    const empty = setup({ omitHealth: true });
    await expect(empty.api.getHealth('k2')).rejects.toThrow(
      'GetClusterHealth returned no health for k2',
    );
  });

  it('forwards listProblems with empty minSeverity and kinds', async () => {
    const { api, seen } = setup();
    await api.listProblems('k1', new AbortController().signal);
    expect(seen.listProblems?.req).toMatchObject({
      clusterId: 'k1',
      minSeverity: '',
      kinds: [],
    });
  });

  it('converts timestamps and clones arrays in queryMetrics', async () => {
    const { api, seen } = setup();
    const from = new Date('2026-12-07T11:00:00Z');
    const to = new Date('2026-12-07T12:00:00Z');
    const fields = [K8sMetricField.CPU_PERCENT];
    const objects = ['default/web-1'];

    await api.queryMetrics(
      {
        clusterId: 'k1',
        from,
        to,
        scope: K8sMetricScope.POD,
        fields,
        objects,
      },
      new AbortController().signal,
    );
    fields.push(K8sMetricField.MEMORY_PERCENT);
    objects.push('default/web-2');

    expect(seen.queryMetrics?.req).toMatchObject({
      clusterId: 'k1',
      scope: K8sMetricScope.POD,
      stepSeconds: 0,
      fields: [K8sMetricField.CPU_PERCENT],
      objects: ['default/web-1'],
    });
    expect(Number(seen.queryMetrics?.req.from?.seconds)).toBe(from.getTime() / 1000);
    expect(Number(seen.queryMetrics?.req.to?.seconds)).toBe(to.getTime() / 1000);

    await api.queryMetrics({
      clusterId: 'k1',
      from,
      to,
      scope: K8sMetricScope.CLUSTER,
      fields: [K8sMetricField.NODES_READY],
      stepSeconds: 300,
    });
    expect(seen.queryMetrics?.req.stepSeconds).toBe(300);
    expect(seen.queryMetrics?.req.objects).toEqual([]);
  });

  it('streams watchHealth and invokes onOpen when headers arrive', async () => {
    const { api, seen } = setup();
    const onOpen = vi.fn();
    const totals: number[] = [];
    for await (const msg of api.watchHealth('k1', {
      signal: new AbortController().signal,
      onOpen,
    })) {
      totals.push(msg.health?.problemsTotal ?? -1);
    }
    expect(seen.watchHealth?.req.clusterId).toBe('k1');
    expect(onOpen).toHaveBeenCalledTimes(1);
    expect(totals).toEqual([1, 0]);
  });
});
