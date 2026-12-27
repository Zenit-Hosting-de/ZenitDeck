import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  K8sHealthState,
  K8sMonitoringService,
  type K8sClusterHealth,
} from '../../../gen/zenitdeck/api/v1/k8smonitoring_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { settle } from '../clusters/spec-helpers';
import { ClusterHealthWidget } from './cluster-health-widget';
import { K8sMonitoringApi } from './k8s-monitoring-api';
import {
  DEFAULT_K8S_MONITORING_SETTINGS,
  K8S_MONITORING_SETTINGS,
} from './k8s-monitoring-settings';
import { testHealth } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sMonitoring;

function deferred<T>() {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((r) => (resolve = r));
  return { promise, resolve };
}

async function setup(answer: () => unknown, widgetRefreshMs = 0) {
  const transport = createRouterTransport((router) =>
    router.service(K8sMonitoringService, { getClusterHealth: () => answer() as never }),
  );
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      {
        provide: K8S_MONITORING_SETTINGS,
        useValue: { ...DEFAULT_K8S_MONITORING_SETTINGS, widgetRefreshMs },
      },
    ],
  });
  const fixture = TestBed.createComponent(ClusterHealthWidget);
  fixture.componentRef.setInput('clusterId', 'k1');
  fixture.componentRef.setInput('clusterName', 'prod');
  await settle(fixture, 6);
  return fixture.nativeElement as HTMLElement;
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('ClusterHealthWidget', () => {
  const originalVisibility = Object.getOwnPropertyDescriptor(document, 'visibilityState');

  afterEach(() => {
    if (originalVisibility) {
      Object.defineProperty(document, 'visibilityState', originalVisibility);
    }
    vi.restoreAllMocks();
    vi.useRealTimers();
    TestBed.resetTestingModule();
  });

  function setVisibility(state: 'visible' | 'hidden') {
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => state,
    });
    document.dispatchEvent(new Event('visibilitychange'));
  }

  it.each([
    [K8sHealthState.HEALTHY, 0, T.zustand.healthy, 'keine Probleme'],
    [K8sHealthState.WARNING, 3, T.zustand.warning, '3 Probleme'],
    [K8sHealthState.CRITICAL, 1, T.zustand.critical, '1 Problem'],
    [K8sHealthState.UNKNOWN, 0, T.zustand.unknown, ''],
  ])('state %s with %s problems', async (state, problemsTotal, badge, problems) => {
    const el = await setup(() => ({ health: testHealth({ state, problemsTotal }) }));
    expect(text(el.querySelector('[data-testid="k8s-cluster-health"]'))).toBe(badge);
    expect(text(el.querySelector('.z-visually-hidden'))).toBe(T.widget.label('prod', badge));
    expect(text(el.querySelector('.caption'))).toBe(problems);
  });

  it('shows "nicht verfügbar" on errors', async () => {
    const el = await setup(() => {
      throw new ConnectError('nope', Code.Unavailable);
    });
    expect(text(el.querySelector('[data-testid="k8s-cluster-health"]'))).toBe(
      T.widget.nichtVerfuegbar,
    );
  });

  it('shows a skeleton while loading, falls back to health clusterName, and filters zero problem counts', async () => {
    const pending = deferred<K8sClusterHealth>();
    const transport = createRouterTransport((router) =>
      router.service(K8sMonitoringService, { getClusterHealth: () => ({ health: testHealth() }) }),
    );
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transport },
        {
          provide: K8S_MONITORING_SETTINGS,
          useValue: { ...DEFAULT_K8S_MONITORING_SETTINGS, widgetRefreshMs: 0 },
        },
      ],
    });
    vi.spyOn(TestBed.inject(K8sMonitoringApi), 'getHealth').mockReturnValue(pending.promise);
    const fixture = TestBed.createComponent(ClusterHealthWidget);
    fixture.componentRef.setInput('clusterId', 'k1');
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('z-skeleton')).not.toBeNull();

    pending.resolve(
      testHealth({
        clusterName: 'eu-central',
        state: K8sHealthState.WARNING,
        problemsTotal: 2,
        problemCounts: [
          { kind: 'pod_crashloop', count: 2 },
          { kind: 'pvc_pending', count: 0 },
        ],
      }),
    );
    await settle(fixture, 6);

    expect(text(el.querySelector('.z-visually-hidden'))).toBe(
      T.widget.label('eu-central', T.zustand.warning),
    );
    expect(el.querySelector('.caption')?.getAttribute('title')).toBe(
      `${T.arten['pod_crashloop']}: 2`,
    );
  });

  it('aborts in-flight request when clusterId changes', async () => {
    const signals: (AbortSignal | undefined)[] = [];
    const transport = createRouterTransport((router) =>
      router.service(K8sMonitoringService, { getClusterHealth: () => ({ health: testHealth() }) }),
    );
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transport },
        {
          provide: K8S_MONITORING_SETTINGS,
          useValue: { ...DEFAULT_K8S_MONITORING_SETTINGS, widgetRefreshMs: 0 },
        },
      ],
    });
    vi.spyOn(TestBed.inject(K8sMonitoringApi), 'getHealth').mockImplementation((id, signal) => {
      signals.push(signal);
      return id === 'k1'
        ? deferred<K8sClusterHealth>().promise
        : Promise.resolve(testHealth({ clusterId: 'k2', state: K8sHealthState.HEALTHY, problemsTotal: 0 }));
    });
    const fixture = TestBed.createComponent(ClusterHealthWidget);
    fixture.componentRef.setInput('clusterId', 'k1');
    fixture.detectChanges();
    expect(signals[0]?.aborted).toBe(false);

    fixture.componentRef.setInput('clusterId', 'k2');
    await settle(fixture, 6);
    expect(signals[0]?.aborted).toBe(true);
    expect(text(fixture.nativeElement.querySelector('[data-testid="k8s-cluster-health"]'))).toBe(
      T.zustand.healthy,
    );
  });

  it('polls only while visible, refreshes on visible, and cleans up on destroy', async () => {
    vi.useFakeTimers();
    setVisibility('visible');
    const transport = createRouterTransport((router) =>
      router.service(K8sMonitoringService, { getClusterHealth: () => ({ health: testHealth() }) }),
    );
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transport },
        {
          provide: K8S_MONITORING_SETTINGS,
          useValue: { ...DEFAULT_K8S_MONITORING_SETTINGS, widgetRefreshMs: 1000 },
        },
      ],
    });
    const getSpy = vi
      .spyOn(TestBed.inject(K8sMonitoringApi), 'getHealth')
      .mockResolvedValue(testHealth());
    const removeSpy = vi.spyOn(document, 'removeEventListener');

    const flush = async () => {
      fixture.detectChanges();
      for (let i = 0; i < 6; i++) {
        await Promise.resolve();
      }
      fixture.detectChanges();
    };

    const fixture = TestBed.createComponent(ClusterHealthWidget);
    fixture.componentRef.setInput('clusterId', 'k1');
    await flush();
    expect(getSpy.mock.calls.length).toBe(1);

    vi.advanceTimersByTime(1000);
    await flush();
    expect(getSpy.mock.calls.length).toBe(2);

    setVisibility('hidden');
    vi.advanceTimersByTime(5000);
    await flush();
    expect(getSpy.mock.calls.length).toBe(2);

    setVisibility('visible');
    await flush();
    expect(getSpy.mock.calls.length).toBe(3);

    fixture.destroy();
    expect(removeSpy).toHaveBeenCalledWith('visibilitychange', expect.any(Function));
    vi.advanceTimersByTime(5000);
    expect(getSpy.mock.calls.length).toBe(3);
  });
});
