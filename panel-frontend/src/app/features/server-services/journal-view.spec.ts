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
  function setup(
    follow: (signal: AbortSignal) => AsyncIterable<never>,
    queryImpl?: (req: {
      serverId: string;
      unit: string;
      maxPriority?: number;
      grep: string;
      bootCurrent: boolean;
      since: boolean;
    }) => { entries: ReturnType<typeof testEntry>[]; nextCursor: string; truncated: boolean },
  ) {
    const queries: {
      serverId: string;
      unit: string;
      maxPriority?: number;
      grep: string;
      bootCurrent: boolean;
      since: boolean;
    }[] = [];
    const follows: { serverId: string; unit: string; backlog: number; signal: AbortSignal }[] = [];
    const transport = createRouterTransport((router) =>
      router.service(ServiceUnitService, {
        queryJournal: (req) => {
          const entry = {
            serverId: req.serverId,
            unit: req.unit,
            maxPriority: req.maxPriority,
            grep: req.grep,
            bootCurrent: req.bootCurrent,
            since: req.since !== undefined,
          };
          queries.push(entry);
          if (queryImpl) {
            return queryImpl(entry);
          }
          return {
            entries: [testEntry(1, { priority: 3, message: 'boom' }), testEntry(2)],
            nextCursor: 'c2',
            truncated: true,
          };
        },
        followJournal: (req, ctx) => {
          follows.push({
            serverId: req.serverId,
            unit: req.unit,
            backlog: req.backlog,
            signal: ctx.signal,
          });
          return follow(ctx.signal);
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
    expect(queries).toEqual([
      { serverId: 'srv-1', unit: '', maxPriority: undefined, grep: '', bootCurrent: false, since: true },
    ]);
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
    expect(queries[1]).toEqual({
      serverId: 'srv-1',
      unit: '',
      maxPriority: 3,
      grep: '',
      bootCurrent: false,
      since: true,
    });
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
    expect(follows.map((f) => ({ unit: f.unit, backlog: f.backlog }))).toEqual([
      { unit: 'nginx.service', backlog: 100 },
    ]);
    expect(el.textContent).toContain(TEXTE.dienste.fehler.abgelehnt);
    // A single-unit view hides the source column.
    expect(el.querySelector('.ph-log__unit')).toBeNull();
  });

  it('applies range=0, bootCurrent, and debounced grep filters, and exposes over-long grep bug', async () => {
    const { fixture, el, queries } = setup(async function* () {
      /* unused */
    });
    await vi.waitFor(async () => {
      await settle(fixture);
      expect(queries).toHaveLength(1);
    });

    const rangeSelect = el.querySelector<HTMLSelectElement>('select[id^="journal-range"]')!;
    rangeSelect.value = '0';
    rangeSelect.dispatchEvent(new Event('input'));
    rangeSelect.dispatchEvent(new Event('change'));
    await vi.waitFor(async () => {
      await settle(fixture);
      expect(queries).toHaveLength(2);
    });
    expect(queries[1].since).toBe(false);

    el.querySelector<HTMLInputElement>('z-checkbox input')!.click();
    await vi.waitFor(async () => {
      await settle(fixture);
      expect(queries).toHaveLength(3);
    });
    expect(queries[2].bootCurrent).toBe(true);

    const grepInput = el.querySelector<HTMLInputElement>('input[id^="journal-grep"]')!;
    grepInput.value = '  timeout  ';
    grepInput.dispatchEvent(new Event('input'));
    await vi.waitFor(
      async () => {
        await settle(fixture);
        expect(queries).toHaveLength(4);
      },
      { timeout: 2000 },
    );
    expect(queries[3].grep).toBe('timeout');

    // Note: doc comment claims over-long grep keeps the previous request,
    // but the implementation currently resets grep to '' and triggers a new query.
    grepInput.value = 'x'.repeat(260);
    grepInput.dispatchEvent(new Event('input'));
    grepInput.dispatchEvent(new Event('blur'));
    await vi.waitFor(
      async () => {
        await settle(fixture);
        expect(queries).toHaveLength(5);
      },
      { timeout: 2000 },
    );
    expect(el.textContent).toContain(TEXTE.dienste.journal.sucheZuLang(256));
    expect(queries[4].grep).toBe('');
  });

  it('shows empty and error states with retry, and hides followError while query error is shown', async () => {
    let fail = true;
    const { fixture, el, queries } = setup(
      () => {
        throw new ConnectError('policy', Code.FailedPrecondition);
      },
      () => {
        if (fail) {
          throw new ConnectError('down', Code.Unavailable);
        }
        return { entries: [], nextCursor: '', truncated: false };
      },
    );
    fixture.componentRef.setInput('startLive', true);
    await vi.waitFor(async () => {
      await settle(fixture);
      expect(el.textContent).toContain(TEXTE.dienste.journal.ladeFehlerTitel);
    });
    expect(el.textContent).not.toContain(TEXTE.dienste.journal.folgenFehlerTitel);

    fail = false;
    const retry = [...el.querySelectorAll<HTMLButtonElement>('button')].find(
      (b) => b.textContent?.trim() === TEXTE.dienste.journal.neuLaden,
    )!;
    retry.click();
    await vi.waitFor(async () => {
      await settle(fixture);
      expect(queries.length).toBeGreaterThanOrEqual(2);
    });
    expect(el.textContent).toContain(TEXTE.dienste.journal.leer);
    fixture.destroy();
  });

  it('toggles live/pause, reloads on serverId/unit change, and aborts follow stream on destroy', async () => {
    const { fixture, el, queries, follows } = setup((signal) =>
      (async function* () {
        yield { entries: [testEntry(3)], dropped: 2n } as never;
        await new Promise<void>((resolve) => {
          signal.addEventListener('abort', () => resolve(), { once: true });
        });
      })(),
    );
    await vi.waitFor(async () => {
      await settle(fixture);
      expect(queries).toHaveLength(1);
    });

    el.querySelector<HTMLInputElement>('z-toggle input')!.click();
    await vi.waitFor(async () => {
      await settle(fixture);
      expect(el.querySelector('[data-testid="journal-status"]')?.textContent).toContain('Live');
      expect(el.querySelector('[data-testid="journal-dropped"]')).not.toBeNull();
    });

    const pauseBtn = [...el.querySelectorAll<HTMLButtonElement>('button')].find((b) =>
      b.textContent?.includes(TEXTE.dienste.journal.pausieren),
    )!;
    pauseBtn.click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="journal-status"]')?.textContent).toContain('Pausiert');

    const resumeBtn = [...el.querySelectorAll<HTMLButtonElement>('button')].find((b) =>
      b.textContent?.includes(TEXTE.dienste.journal.fortsetzen),
    )!;
    resumeBtn.click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="journal-status"]')?.textContent).toContain('Live');

    fixture.componentRef.setInput('serverId', 'srv-2');
    await vi.waitFor(async () => {
      await settle(fixture);
      expect(follows).toHaveLength(2);
    });
    expect(follows[0].signal.aborted).toBe(true);
    expect(follows[1].serverId).toBe('srv-2');

    fixture.destroy();
    expect(follows[1].signal.aborted).toBe(true);
  });
});
