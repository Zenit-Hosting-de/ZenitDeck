import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  K8sMonitoringService,
  type K8sClusterHealth,
} from '../../../gen/zenitdeck/api/v1/k8smonitoring_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { K8sMonitoringTab } from './k8s-monitoring-tab';
import {
  DEFAULT_K8S_MONITORING_SETTINGS,
  K8S_MONITORING_SETTINGS,
} from './k8s-monitoring-settings';
import { testHealth, testProblem, ts } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sMonitoring;

interface SetupOpts {
  watchError?: ConnectError;
  noProblems?: boolean;
  health?: K8sClusterHealth;
  problemsErrorAttempts?: number;
  problemsTruncated?: boolean;
  metricsErrorOnce?: ConnectError;
  metricsTruncated?: boolean;
  maxProblems?: number;
  historyRefreshMs?: number;
}

async function setup(opts: SetupOpts = {}) {
  const calls: string[] = [];
  let problemsAttempt = 0;
  let metricsAttempt = 0;
  const watchSignals: AbortSignal[] = [];
  const transport = createRouterTransport((router) =>
    router.service(K8sMonitoringService, {
      async *watchClusterHealth(req, ctx) {
        calls.push(`watch:${req.clusterId}`);
        watchSignals.push(ctx.signal);
        if (opts.watchError) {
          throw opts.watchError;
        }
        yield {
          health:
            opts.health ??
            testHealth({
              certificates: [
                {
                  source: 'configmap kube-system/kube-root-ca.crt',
                  subject: 'CN=k3s-server-ca',
                  daysLeft: 5,
                  isCa: true,
                },
              ],
            }),
        };
        await new Promise((resolve) => ctx.signal.addEventListener('abort', resolve));
      },
      getClusterHealth: () => ({ health: opts.health ?? testHealth() }),
      listProblems: (req) => {
        calls.push(`problems:${req.clusterId}`);
        problemsAttempt++;
        if (opts.problemsErrorAttempts && problemsAttempt <= opts.problemsErrorAttempts) {
          throw new ConnectError('problems down', Code.Unavailable);
        }
        return {
          problems: opts.noProblems
            ? []
            : [
                testProblem(),
                testProblem({
                  kind: 'node_not_ready',
                  severity: 'critical',
                  name: 'node-02',
                  node: '',
                  namespace: '',
                  message: '<b>kubelet stopped</b>',
                }),
                testProblem({ kind: 'pvc_pending', name: 'data', node: '' }),
              ],
          checkedAt: ts('2026-12-07T11:59:00Z'),
          truncated: opts.problemsTruncated ?? false,
        };
      },
      queryClusterMetrics: (req) => {
        calls.push(`metrics:${req.clusterId}:${req.scope}:${req.fields.length}`);
        metricsAttempt++;
        if (opts.metricsErrorOnce && metricsAttempt === 1) {
          throw opts.metricsErrorOnce;
        }
        return {
          series: [
            {
              field: 'cpu_percent',
              object: '',
              unit: 'percent',
              points: [{ time: ts('2026-12-07T11:30:00Z'), value: 25 }],
            },
          ],
          stepSeconds: 60,
          truncated: opts.metricsTruncated ?? false,
        };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      {
        provide: K8S_MONITORING_SETTINGS,
        useValue: {
          ...DEFAULT_K8S_MONITORING_SETTINGS,
          historyRefreshMs: opts.historyRefreshMs ?? 0,
          maxProblems: opts.maxProblems ?? DEFAULT_K8S_MONITORING_SETTINGS.maxProblems,
          watchFailuresBeforePolling: 1,
          streamRetryMs: 3_600_000,
          pollIntervalMs: 3_600_000,
        },
      },
    ],
  });
  const fixture = TestBed.createComponent(K8sMonitoringTab);
  fixture.componentRef.setInput('clusterId', 'k1');
  await settle(fixture, 8);
  const el = fixture.nativeElement as HTMLElement;
  return { fixture, el, calls, watchSignals };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('K8sMonitoringTab', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('shows the live health summary', async () => {
    const { el, calls } = await setup();
    expect(calls).toContain('watch:k1');
    expect(text(el.querySelector('[data-testid="k8s-mon-live"]'))).toBe(T.live.live);
    expect(text(el.querySelector('[data-testid="k8s-mon-state"]'))).toBe(T.zustand.warning);
    const metrics = text(el.querySelector('[data-testid="k8s-mon-metrics"]'));
    expect(metrics).toContain('2 von 3');
    expect(metrics).toContain('36 von 40');
    expect(el.querySelectorAll('[data-testid="k8s-certificate"]')).toHaveLength(1);
  });

  it('lists problems with links and plain text messages', async () => {
    const { el, fixture } = await setup();
    const rows = [...el.querySelectorAll('[data-testid="k8s-problem"]')];
    expect(rows).toHaveLength(3);
    // Critical first, linked to the node detail; HTML is shown as text.
    expect(rows[0].querySelector('a')?.getAttribute('href')).toBe('/kubernetes/k1/nodes/node-02');
    expect(text(rows[0])).toContain('<b>kubelet stopped</b>');
    expect(rows[0].querySelector('b')).toBeNull();
    // Pod and PVC link into the explorer, the pod's node into the node detail.
    const pod = rows.find((r) => text(r).includes('web-6d4b-abcde'))!;
    expect([...pod.querySelectorAll('a')].map((a) => a.getAttribute('href'))).toEqual([
      '/kubernetes/k1/explorer/core/v1/pods/default/web-6d4b-abcde',
      '/kubernetes/k1/nodes/node-02',
    ]);
    const pvc = rows.find((r) => text(r).includes(T.arten['pvc_pending']))!;
    expect(pvc.querySelector('a')?.getAttribute('href')).toMatch(
      /^\/kubernetes\/k1\/explorer\/core\/v1\/persistentvolumeclaims\//,
    );

    typeInto(el.querySelector<HTMLSelectElement>('#k8s-mon-kind')!, 'pvc_pending');
    await settle(fixture);
    expect(el.querySelectorAll('[data-testid="k8s-problem"]')).toHaveLength(1);
  });

  it('shows an empty state without problems', async () => {
    const { el } = await setup({ noProblems: true });
    expect(el.querySelector('[data-testid="k8s-mon-no-problems"]')).not.toBeNull();
  });

  it('draws the usage charts for the selected range', async () => {
    const { el, fixture, calls } = await setup();
    expect(el.querySelectorAll('app-ph-timeseries-chart')).toHaveLength(4);
    expect(calls.filter((c) => c.startsWith('metrics'))).toEqual(['metrics:k1:1:6']);
    typeInto(el.querySelector<HTMLSelectElement>('#k8s-mon-range')!, '24h');
    await settle(fixture, 6);
    expect(calls.filter((c) => c.startsWith('metrics'))).toHaveLength(2);
  });

  it('shows health warning alerts for disconnected agent, unreachable API, collector error, and missing metrics', async () => {
    const disconnected = await setup({
      health: testHealth({
        agentConnected: false,
        error: 'scrape failed',
        metricsAvailable: false,
        metricsError: 'metrics-server missing',
        certificates: [],
      }),
    });
    expect(text(disconnected.el)).toContain(T.agentGetrennt);
    expect(text(disconnected.el.querySelector('[data-testid="k8s-mon-error"]'))).toContain(
      'scrape failed',
    );
    expect(text(disconnected.el)).toContain(T.ohneMetriken);
    expect(text(disconnected.el)).toContain('metrics-server missing');
    expect(disconnected.el.querySelectorAll('[data-testid="k8s-certificate"]')).toHaveLength(0);
    TestBed.resetTestingModule();

    const apiDown = await setup({
      health: testHealth({ agentConnected: true, apiServerReachable: false }),
    });
    expect(text(apiDown.el)).toContain(T.apiNichtErreichbar);
  });

  it('shows problem and history error alerts with working retry and truncation notices', async () => {
    const { el, fixture } = await setup({
      problemsErrorAttempts: 2,
      metricsErrorOnce: new ConnectError('metrics down', Code.Unavailable),
      problemsTruncated: true,
      maxProblems: 1,
      metricsTruncated: true,
    });

    const buttons = [...el.querySelectorAll('button')].filter(
      (b) => b.textContent?.trim() === T.erneutLaden,
    );
    expect(buttons).toHaveLength(2);
    expect(text(el)).toContain(T.verlauf.ladeFehler);

    buttons[0].click();
    await settle(fixture, 6);
    expect(el.querySelectorAll('[data-testid="k8s-problem"]')).toHaveLength(1);
    expect(text(el)).toContain(T.probleme.mehr(2));

    buttonByText(el, T.erneutLaden).click();
    await settle(fixture, 6);
    expect(el.querySelectorAll('app-ph-timeseries-chart')).toHaveLength(4);
    expect(text(el)).toContain(T.verlauf.gekuerzt);
  });

  it('restarts watch and reloads resources when clusterId changes and cleans up on destroy', async () => {
    const removeSpy = vi.spyOn(document, 'removeEventListener');
    const { fixture, calls, watchSignals } = await setup({ historyRefreshMs: 60_000 });
    expect(calls).toContain('watch:k1');
    expect(watchSignals[0].aborted).toBe(false);

    fixture.componentRef.setInput('clusterId', 'k2');
    await settle(fixture, 8);
    expect(watchSignals[0].aborted).toBe(true);
    expect(calls).toContain('watch:k2');
    expect(calls).toContain('problems:k2');
    expect(calls.some((c) => c.startsWith('metrics:k2:'))).toBe(true);

    fixture.destroy();
    expect(watchSignals.at(-1)?.aborted).toBe(true);
    expect(removeSpy).toHaveBeenCalledWith('visibilitychange', expect.any(Function));
    removeSpy.mockRestore();
  });

  it('shows an error when access is denied', async () => {
    const { el } = await setup({ watchError: new ConnectError('denied', Code.PermissionDenied) });
    expect(text(el)).toContain(T.ladeFehler);
    expect(text(el.querySelector('[data-testid="k8s-mon-live"]'))).toBe(T.live.gestoppt);
  });
});
