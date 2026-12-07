import { TestBed } from '@angular/core/testing';
import { timestampDate } from '@bufbuild/protobuf/wkt';
import { createRouterTransport } from '@connectrpc/connect';
import { MetricField, MetricsService } from '../../../gen/zenitdeck/api/v1/metrics_pb';
import { testSample } from '../../testing/fixtures';
import { MetricsApi } from './metrics-api';
import { CONNECT_TRANSPORT } from './transport';

describe('MetricsApi', () => {
  const calls: unknown[] = [];

  beforeEach(() => {
    calls.length = 0;
    const transport = createRouterTransport((router) =>
      router.service(MetricsService, {
        getLatest: (req) => {
          calls.push({ latest: req.serverIds });
          return { latest: { a: testSample() } };
        },
        queryRange: (req) => {
          calls.push({
            id: req.serverId,
            from: req.from && timestampDate(req.from).toISOString(),
            to: req.to && timestampDate(req.to).toISOString(),
            fields: req.fields,
            disks: req.includeDisks,
            step: req.stepSeconds,
          });
          return { series: [{ name: 'cpu', unit: 'percent', points: [] }] };
        },
        async *watchLatest(req) {
          calls.push({ watch: req.serverIds });
          yield { serverId: 'a', sample: testSample() };
          yield { serverId: 'b', sample: testSample() };
        },
      }),
    );
    TestBed.configureTestingModule({ providers: [{ provide: CONNECT_TRANSPORT, useValue: transport }] });
  });

  it('loads the latest samples as a map', async () => {
    const latest = await TestBed.inject(MetricsApi).getLatest(['a']);
    expect([...latest.keys()]).toEqual(['a']);
    expect(calls).toEqual([{ latest: ['a'] }]);
  });

  it('queries a range', async () => {
    const series = await TestBed.inject(MetricsApi).queryRange({
      serverId: 'a',
      from: new Date('2026-12-07T11:00:00Z'),
      to: new Date('2026-12-07T12:00:00Z'),
      fields: [MetricField.CPU],
      includeDisks: true,
    });
    expect(series.map((s) => s.name)).toEqual(['cpu']);
    expect(calls).toEqual([
      {
        id: 'a',
        from: '2026-12-07T11:00:00.000Z',
        to: '2026-12-07T12:00:00.000Z',
        fields: [MetricField.CPU],
        disks: true,
        step: 0,
      },
    ]);
  });

  it('streams samples and reports the open stream', async () => {
    const onOpen = vi.fn();
    const ids: string[] = [];
    for await (const msg of TestBed.inject(MetricsApi).watchLatest(['a', 'b'], { onOpen })) {
      ids.push(msg.serverId);
    }
    expect(ids).toEqual(['a', 'b']);
    expect(onOpen).toHaveBeenCalled();
    expect(calls).toEqual([{ watch: ['a', 'b'] }]);
  });
});
