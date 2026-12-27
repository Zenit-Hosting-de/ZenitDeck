import { ChangeDetectionStrategy, Component, DestroyRef, inject } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { AlertService } from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { AlertsLive } from './alerts-live';
import { ALERTS_SETTINGS, DEFAULT_ALERTS_SETTINGS } from './alerts-settings';
import { testAlert } from './testing';

@Component({
  selector: 'app-test-live-consumer',
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: '',
})
class TestConsumer {
  readonly live = inject(AlertsLive);
  constructor() {
    this.live.acquire(inject(DestroyRef));
  }
}

async function flush(rounds = 15): Promise<void> {
  for (let i = 0; i < rounds; i++) {
    await Promise.resolve();
  }
}

function setup(streamError: ConnectError = new ConnectError('no streams', Code.Unimplemented)) {
  let listCalls = 0;
  let watchCalls = 0;
  const sessionExpired = vi.fn();
  const transport = createRouterTransport((router) =>
    router.service(AlertService, {
      listAlerts: () => {
        listCalls++;
        return { alerts: [testAlert()] };
      },
      // eslint-disable-next-line require-yield
      async *watchAlerts() {
        watchCalls++;
        throw streamError;
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: AuthRedirect, useValue: { sessionExpired } },
      {
        provide: ALERTS_SETTINGS,
        useValue: { ...DEFAULT_ALERTS_SETTINGS, pollIntervalMs: 60_000, streamRetryMs: 60_000 },
      },
    ],
  });
  return {
    live: TestBed.inject(AlertsLive),
    counts: () => ({ listCalls, watchCalls }),
    sessionExpired,
  };
}

describe('AlertsLive', () => {
  it('reference-counts consumers so the shared feed starts once and stops when the last releases', async () => {
    const { live, counts } = setup();
    expect(live.feed.running).toBe(false);

    const releaseA = live.acquire();
    await vi.waitFor(() => expect(counts().watchCalls).toBe(1));
    expect(live.feed.running).toBe(true);

    const releaseB = live.acquire();
    await new Promise((r) => setTimeout(r, 10));
    expect(counts().watchCalls).toBe(1);

    releaseA();
    // Releasing twice must be idempotent and not underflow the consumer count.
    releaseA();
    expect(live.feed.running).toBe(true);

    releaseB();
    expect(live.feed.running).toBe(false);
  });

  it('automatically releases a consumer when its DestroyRef fires', async () => {
    const { live } = setup();
    const fixtureA = TestBed.createComponent(TestConsumer);
    const fixtureB = TestBed.createComponent(TestConsumer);
    await flush();
    expect(live.feed.running).toBe(true);

    fixtureA.destroy();
    expect(live.feed.running).toBe(true);

    fixtureB.destroy();
    expect(live.feed.running).toBe(false);
  });

  it('redirects on Unauthenticated and restarts if another consumer acquires afterwards', async () => {
    const { live, sessionExpired } = setup(new ConnectError('expired', Code.Unauthenticated));
    const releaseA = live.acquire();
    await vi.waitFor(() => expect(sessionExpired).toHaveBeenCalledTimes(1));
    expect(live.feed.running).toBe(false);

    // Feed stopped while releaseA is still held; acquiring again restarts it.
    const releaseB = live.acquire();
    expect(live.feed.running).toBe(true);
    releaseA();
    releaseB();
    expect(live.feed.running).toBe(false);
  });
});
