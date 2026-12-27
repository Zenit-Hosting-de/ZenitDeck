import { ChangeDetectionStrategy, Component } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { Router, provideRouter } from '@angular/router';
import { RouterTestingHarness } from '@angular/router/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { AlertService, AlertState } from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { TEXTE } from '../../i18n/texte';
import { AlertsLive } from './alerts-live';
import { AlertsPage } from './alerts-page';
import { ALERTS_SETTINGS, DEFAULT_ALERTS_SETTINGS } from './alerts-settings';
import { settle } from './spec-helpers';
import { testAlert } from './testing';

@Component({
  selector: 'app-dummy-alerts-tab',
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: '',
})
class DummyTab {}

async function setup(options: {
  alerts?: ReturnType<typeof testAlert>[];
  listError?: Error;
  initialUrl?: string;
} = {}) {
  const transport = createRouterTransport((router) =>
    router.service(AlertService, {
      listAlerts: (req) => {
        if (options.listError) {
          throw options.listError;
        }
        return {
          alerts: req.states.includes(AlertState.FIRING) ? (options.alerts ?? []) : [],
        };
      },
      // eslint-disable-next-line require-yield
      async *watchAlerts() {
        throw new ConnectError('no streams in tests', Code.Unimplemented);
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      provideRouter([
        {
          path: 'alerts',
          component: AlertsPage,
          children: [
            { path: '', pathMatch: 'full', component: DummyTab },
            { path: 'regeln', component: DummyTab },
            { path: 'kanaele', component: DummyTab },
          ],
        },
      ]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      {
        provide: ALERTS_SETTINGS,
        useValue: { ...DEFAULT_ALERTS_SETTINGS, pollIntervalMs: 15_000, streamRetryMs: 60_000 },
      },
    ],
  });
  const harness = await RouterTestingHarness.create(options.initialUrl ?? '/alerts');
  await settle(harness.fixture);
  return {
    fixture: harness.fixture,
    el: harness.routeNativeElement as HTMLElement,
    live: TestBed.inject(AlertsLive),
    router: TestBed.inject(Router),
  };
}

describe('AlertsPage', () => {
  it('renders header count, live badge, and tabs with active state', async () => {
    const { el, router, fixture } = await setup({
      alerts: [testAlert({ id: 'a1' }), testAlert({ id: 'a2' })],
      initialUrl: '/alerts',
    });

    expect(el.textContent).toContain(TEXTE.alarme.titel);
    expect(el.textContent).toContain(TEXTE.alarme.liste.anzahlAktiv(2));

    const badge = el.querySelector('[data-testid="alerts-live"]');
    expect(badge?.textContent?.trim()).toBe(TEXTE.alarme.live.abfrage(15));

    const links = [...el.querySelectorAll<HTMLAnchorElement>('nav a')];
    expect(links.map((a) => a.textContent?.trim())).toEqual([
      TEXTE.alarme.tabs.alarme,
      TEXTE.alarme.tabs.regeln,
      TEXTE.alarme.tabs.kanaele,
    ]);
    expect(links.map((a) => a.getAttribute('href'))).toEqual([
      '/alerts',
      '/alerts/regeln',
      '/alerts/kanaele',
    ]);
    expect(links[0]?.getAttribute('aria-current')).toBe('page');

    await router.navigateByUrl('/alerts/regeln');
    await settle(fixture);
    expect(links[0]?.getAttribute('aria-current')).toBeNull();
    expect(links[1]?.getAttribute('aria-current')).toBe('page');

    await router.navigateByUrl('/alerts/kanaele');
    await settle(fixture);
    expect(links[2]?.getAttribute('aria-current')).toBe('page');
  });

  it('shows default subtitle and error status badge when loading fails', async () => {
    const { el } = await setup({ listError: new ConnectError('down', Code.Unavailable) });

    expect(el.textContent).toContain(TEXTE.alarme.untertitel);
    expect(el.querySelector('[data-testid="alerts-live"]')?.textContent?.trim()).toBe(
      TEXTE.alarme.live.fehler,
    );
  });

  it('acquires AlertsLive on creation and stops the feed on destroy', async () => {
    const { fixture, live } = await setup();
    expect(live.feed.running).toBe(true);
    fixture.destroy();
    expect(live.feed.running).toBe(false);
  });
});
