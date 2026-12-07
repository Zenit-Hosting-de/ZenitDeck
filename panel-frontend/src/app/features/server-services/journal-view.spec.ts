import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { ServiceUnitService } from '../../../gen/zenitdeck/api/v1/services_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { JournalView, followStatusView } from './journal-view';
import type { FollowMode } from './journal-session';
import { testEntry } from './testing';
import { TEXTE } from '../../i18n/texte';

describe('followStatusView', () => {
  it.each<{ mode: FollowMode; paused: boolean; retry: number; badge: string; text: string }>([
    { mode: 'off', paused: false, retry: 0, badge: 'neutral', text: 'Live aus' },
    { mode: 'connecting', paused: false, retry: 0, badge: 'info', text: 'Verbindet' },
    { mode: 'live', paused: false, retry: 0, badge: 'success', text: 'Live' },
    { mode: 'live', paused: true, retry: 0, badge: 'warning', text: 'Pausiert' },
    { mode: 'reconnecting', paused: false, retry: 2500, badge: 'warning', text: 'Neuer Versuch in 3 s' },
    { mode: 'reconnecting', paused: false, retry: 0, badge: 'warning', text: 'Neuer Versuch in 1 s' },
    { mode: 'failed', paused: false, retry: 0, badge: 'danger', text: 'Live-Protokoll beendet' },
  ])('$mode paused=$paused', ({ mode, paused, retry, badge, text }) => {
    expect(followStatusView(mode, paused, retry)).toEqual({ badge, text });
  });
});

describe('JournalView', () => {
  function setup(follow: () => AsyncIterable<never>) {
    const queries: { unit: string; maxPriority?: number; since: boolean }[] = [];
    const follows: unknown[] = [];
    const transport = createRouterTransport((router) =>
      router.service(ServiceUnitService, {
        queryJournal: (req) => {
          queries.push({ unit: req.unit, maxPriority: req.maxPriority, since: req.since !== undefined });
          return {
            entries: [testEntry(1, { priority: 3, message: 'boom' }), testEntry(2)],
            nextCursor: 'c2',
            truncated: true,
          };
        },
        followJournal: (req) => {
          follows.push({ unit: req.unit, backlog: req.backlog });
          return follow();
        },
      }),
    );
    TestBed.configureTestingModule({
      providers: [provideRouter([]), { provide: CONNECT_TRANSPORT, useValue: transport }],
    });
    const fixture = TestBed.createComponent(JournalView);
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.componentRef.setInput('title', 'Systemprotokoll');
    return { fixture, el: fixture.nativeElement as HTMLElement, queries, follows };
  }

  async function settle(fixture: { whenStable(): Promise<unknown>; detectChanges(): void }) {
    await fixture.whenStable();
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
  }

  it('loads the journal and reloads when the priority changes', async () => {
    const { fixture, el, queries, follows } = setup(async function* () {
      /* unused */
    });
    await vi.waitFor(async () => {
      await settle(fixture);
      expect(el.querySelectorAll('[data-testid="log-line"]')).toHaveLength(2);
    });
    expect(queries).toEqual([{ unit: '', maxPriority: undefined, since: true }]);
    expect(follows).toEqual([]);
    expect(el.querySelectorAll('[data-testid="log-line"]')).toHaveLength(2);
    expect(el.textContent).toContain('boom');
    expect(el.textContent).toContain(TEXTE.dienste.journal.aeltereLaden);
    expect(el.querySelector('[data-testid="journal-status"]')?.textContent).toContain('Live aus');

    const select = el.querySelector<HTMLSelectElement>('select[id^="journal-priority"]');
    if (!select) {
      throw new Error('no priority select');
    }
    select.value = '3';
    select.dispatchEvent(new Event('input'));
    select.dispatchEvent(new Event('change'));
    await vi.waitFor(async () => {
      await settle(fixture);
      expect(queries).toHaveLength(2);
    });
    expect(queries[1]).toEqual({ unit: '', maxPriority: 3, since: true });
  });

  it('starts live when asked and reports a permanent stream error', async () => {
    const { fixture, el, follows } = setup(() => {
      throw new ConnectError('policy', Code.FailedPrecondition);
    });
    fixture.componentRef.setInput('unit', 'nginx.service');
    fixture.componentRef.setInput('startLive', true);
    await settle(fixture);
    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(el.querySelector('[data-testid="journal-status"]')?.textContent).toContain('Live-Protokoll beendet');
    });
    expect(follows).toEqual([{ unit: 'nginx.service', backlog: 100 }]);
    expect(el.textContent).toContain(TEXTE.dienste.fehler.abgelehnt);
    // A single-unit view hides the source column.
    expect(el.querySelector('.ph-log__unit')).toBeNull();
  });
});
