import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  K8sHealthState,
  K8sMonitoringService,
} from '../../../gen/zenitdeck/api/v1/k8smonitoring_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { settle } from '../clusters/spec-helpers';
import { ClusterHealthWidget } from './cluster-health-widget';
import {
  DEFAULT_K8S_MONITORING_SETTINGS,
  K8S_MONITORING_SETTINGS,
} from './k8s-monitoring-settings';
import { testHealth } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sMonitoring;

async function setup(answer: () => unknown) {
  const transport = createRouterTransport((router) =>
    router.service(K8sMonitoringService, { getClusterHealth: () => answer() as never }),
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
  const fixture = TestBed.createComponent(ClusterHealthWidget);
  fixture.componentRef.setInput('clusterId', 'k1');
  fixture.componentRef.setInput('clusterName', 'prod');
  await settle(fixture, 6);
  return fixture.nativeElement as HTMLElement;
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('ClusterHealthWidget', () => {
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
});
