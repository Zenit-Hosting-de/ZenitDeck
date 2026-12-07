import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { AlertService, AlertSeverity, AlertState } from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { AlertBadge } from './alert-badge';
import { AlertsLive } from './alerts-live';
import { settle } from './spec-helpers';
import { testAlert } from './testing';

async function setup(open: ReturnType<typeof testAlert>[]) {
  const transport = createRouterTransport((router) =>
    router.service(AlertService, {
      listAlerts: (req) => ({ alerts: req.states.includes(AlertState.FIRING) ? open : [] }),
      // eslint-disable-next-line require-yield
      async *watchAlerts() {
        throw new ConnectError('no streams in tests', Code.Unimplemented);
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [provideRouter([]), { provide: CONNECT_TRANSPORT, useValue: transport }],
  });
  const fixture = TestBed.createComponent(AlertBadge);
  await settle(fixture);
  return { fixture, el: fixture.nativeElement as HTMLElement };
}

describe('AlertBadge', () => {
  it('shows the number of firing critical alerts and links to the alerts', async () => {
    const { el } = await setup([
      testAlert({ id: '1' }),
      testAlert({ id: '2' }),
      testAlert({ id: '3', severity: AlertSeverity.WARNING }),
    ]);
    const link = el.querySelector('a[data-testid="alert-badge"]');
    expect(link?.textContent?.trim()).toBe('2');
    expect(link?.getAttribute('aria-label')).toBe('2 kritische Alarme aktiv');
    expect(link?.getAttribute('href')).toBe('/alerts');
  });

  it('renders nothing without critical alerts', async () => {
    const { el } = await setup([testAlert({ severity: AlertSeverity.WARNING })]);
    expect(el.querySelector('[data-testid="alert-badge"]')).toBeNull();
  });

  it('stops the shared feed when the last consumer goes away', async () => {
    const { fixture } = await setup([]);
    const live = TestBed.inject(AlertsLive);
    expect(live.feed.running).toBe(true);
    fixture.destroy();
    expect(live.feed.running).toBe(false);
  });
});
