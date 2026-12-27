import { Component, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { ServiceUnitService } from '../../../gen/zenitdeck/api/v1/services_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { injectJournalSession } from './inject-journal-session';
import type { JournalRequest, JournalSession } from './journal-session';
import { DEFAULT_SERVICES_SETTINGS, SERVICES_SETTINGS } from './services-settings';
import { testEntry } from './testing';

const REQUEST: JournalRequest = {
  filter: { serverId: 'srv-1', unit: 'nginx.service', grep: '', maxPriority: undefined },
  rangeSeconds: 3600,
  bootCurrent: false,
};

@Component({
  selector: 'app-test-journal-host',
  template: '',
})
class TestHostComponent {
  readonly session: JournalSession = injectJournalSession();
  readonly alive = signal(true);
}

describe('injectJournalSession', () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it('wires ServicesApi, settings, and AuthRedirect.sessionExpired', async () => {
    const queryLimits: number[] = [];
    const followBacklogs: number[] = [];
    let failUnauth = false;
    const authRedirect = { sessionExpired: vi.fn() };

    const transport = createRouterTransport((router) =>
      router.service(ServiceUnitService, {
        queryJournal: (req) => {
          queryLimits.push(req.limit);
          if (failUnauth) {
            throw new ConnectError('expired', Code.Unauthenticated);
          }
          return { entries: [testEntry(1)], nextCursor: 'c1', truncated: false };
        },
        async *followJournal(req) {
          followBacklogs.push(req.backlog);
          yield { entries: [testEntry(2)], dropped: 0n };
        },
      }),
    );

    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: AuthRedirect, useValue: authRedirect },
        {
          provide: SERVICES_SETTINGS,
          useValue: {
            ...DEFAULT_SERVICES_SETTINGS,
            journal: {
              ...DEFAULT_SERVICES_SETTINGS.journal,
              queryLimit: 12,
              followBacklog: 7,
            },
          },
        },
      ],
    });

    const fixture = TestBed.createComponent(TestHostComponent);
    const { session } = fixture.componentInstance;

    await session.load(REQUEST, true);
    await vi.waitFor(() => {
      expect(followBacklogs).toEqual([7]);
    });
    expect(queryLimits).toEqual([12]);
    expect(session.entries().map((e) => e.id)).toEqual(['c1', 'c2']);

    failUnauth = true;
    await session.load(REQUEST, false);
    expect(authRedirect.sessionExpired).toHaveBeenCalledTimes(1);
    fixture.destroy();
  });

  it('aborts active follow stream and reconnect sleep timer when destroyed', async () => {
    vi.useFakeTimers();
    let followAttempts = 0;
    let aborted = false;

    const transport = createRouterTransport((router) =>
      router.service(ServiceUnitService, {
        queryJournal: () => ({ entries: [], nextCursor: '', truncated: false }),
        // eslint-disable-next-line require-yield
        async *followJournal(_req, ctx) {
          followAttempts++;
          ctx.signal.addEventListener('abort', () => {
            aborted = true;
          });
          throw new ConnectError('offline', Code.Unavailable);
        },
      }),
    );

    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: CONNECT_TRANSPORT, useValue: transport },
        {
          provide: SERVICES_SETTINGS,
          useValue: {
            ...DEFAULT_SERVICES_SETTINGS,
            journal: {
              ...DEFAULT_SERVICES_SETTINGS.journal,
              followBackoffInitialMs: 5000,
              followBackoffMaxMs: 5000,
            },
          },
        },
      ],
    });

    const fixture = TestBed.createComponent(TestHostComponent);
    const { session } = fixture.componentInstance;

    await session.load(REQUEST, true);
    await Promise.resolve();
    await Promise.resolve();
    await vi.waitFor(() => {
      expect(session.mode()).toBe('reconnecting');
    });
    expect(followAttempts).toBe(1);

    fixture.destroy();
    expect(aborted).toBe(true);
    expect(session.mode()).toBe('off');

    await vi.advanceTimersByTimeAsync(20_000);
    expect(followAttempts).toBe(1);
  });
});
