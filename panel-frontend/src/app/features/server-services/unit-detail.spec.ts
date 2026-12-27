import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import type { Unit } from '../../../gen/zenitdeck/agent/v1/services_pb';
import { ServiceUnitService } from '../../../gen/zenitdeck/api/v1/services_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { TEXTE } from '../../i18n/texte';
import { testEntry, testUnit } from './testing';
import { UnitDetail } from './unit-detail';

const T = TEXTE.dienste.detail;

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 4; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

interface SetupOptions {
  serverId?: string;
  unit?: string;
  revision?: number;
  getUnit?: (req: { serverId: string; unit: string }, signal: AbortSignal) => Promise<Unit> | Unit;
  follow?: (signal: AbortSignal) => AsyncIterable<{ entries: ReturnType<typeof testEntry>[]; dropped: bigint }>;
  skipSettle?: boolean;
}

async function setup(options: SetupOptions = {}) {
  const getCalls: { serverId: string; unit: string }[] = [];
  const journalCalls: { serverId: string; unit: string }[] = [];
  const followSignals: AbortSignal[] = [];

  const transport = createRouterTransport((router) =>
    router.service(ServiceUnitService, {
      getUnit: async (req, ctx) => {
        getCalls.push({ serverId: req.serverId, unit: req.unit });
        if (options.getUnit) {
          return { unit: await options.getUnit(req, ctx.signal) };
        }
        return {
          unit: testUnit({
            name: req.unit,
            description: `Desc ${req.unit}`,
            memoryBytes: 8192n,
            cpuNsec: 2_500_000_000n,
            restarts: 4,
          }),
        };
      },
      queryJournal: (req) => {
        journalCalls.push({ serverId: req.serverId, unit: req.unit });
        return { entries: [testEntry(1, { unit: req.unit })], nextCursor: 'c1', truncated: false };
      },
      followJournal: (_req, ctx) => {
        followSignals.push(ctx.signal);
        if (options.follow) {
          return options.follow(ctx.signal);
        }
        // eslint-disable-next-line require-yield
        return (async function* () {
          await new Promise<void>((resolve) => {
            ctx.signal.addEventListener('abort', () => resolve(), { once: true });
          });
        })();
      },
    }),
  );

  TestBed.configureTestingModule({
    providers: [provideRouter([]), { provide: CONNECT_TRANSPORT, useValue: transport }],
  });

  const fixture = TestBed.createComponent(UnitDetail);
  const loaded: Unit[] = [];
  const closed = vi.fn();
  fixture.componentInstance.loaded.subscribe((u) => loaded.push(u));
  fixture.componentInstance.closed.subscribe(closed);
  fixture.componentRef.setInput('serverId', options.serverId ?? 'srv-1');
  fixture.componentRef.setInput('unit', options.unit ?? 'nginx.service');
  fixture.componentRef.setInput('revision', options.revision ?? 0);
  if (options.skipSettle) {
    fixture.detectChanges();
  } else {
    await settle(fixture);
  }

  return {
    fixture,
    el: fixture.nativeElement as HTMLElement,
    getCalls,
    journalCalls,
    followSignals,
    loaded,
    closed,
  };
}

describe('UnitDetail', () => {
  it('shows a skeleton while status is loading', async () => {
    let resolveUnit!: (u: Unit) => void;
    const { fixture, el } = await setup({
      skipSettle: true,
      getUnit: () =>
        new Promise<Unit>((resolve) => {
          resolveUnit = resolve;
        }),
    });
    expect(el.querySelector('z-skeleton')).not.toBeNull();
    expect(el.querySelector('z-panel')?.getAttribute('aria-label')).toBe(T.laedt);

    await vi.waitFor(() => {
      fixture.detectChanges();
      expect(resolveUnit).toBeDefined();
    });
    resolveUnit(testUnit({ name: 'nginx.service', restarts: 1 }));
    await settle(fixture);
    expect(el.querySelector('z-skeleton')).toBeNull();
    expect(el.querySelector('z-spec-list')).not.toBeNull();
    fixture.destroy();
  });

  it('renders unit facts, emits loaded, and starts live single-unit journal', async () => {
    const { el, getCalls, journalCalls, followSignals, loaded, fixture } = await setup();
    expect(getCalls).toEqual([{ serverId: 'srv-1', unit: 'nginx.service' }]);
    expect(journalCalls).toEqual([{ serverId: 'srv-1', unit: 'nginx.service' }]);
    expect(followSignals).toHaveLength(1);
    expect(loaded.map((u) => u.name)).toEqual(['nginx.service']);
    expect(el.textContent).toContain(T.statusTitel('nginx.service'));
    expect(el.textContent).toContain(T.protokollTitel('nginx.service'));
    expect(el.textContent).toContain('Desc nginx.service');
    expect(el.textContent).toContain('8\u00a0KiB');
    expect(el.textContent).toContain('4');
    // Single-unit journal hides the unit column.
    expect(el.querySelector('.ph-log__unit')).toBeNull();
    fixture.destroy();
  });

  it('shows a mapped error alert with retry when getUnit fails', async () => {
    let shouldFail = true;
    const { fixture, el, getCalls, loaded } = await setup({
      getUnit: (req) => {
        if (shouldFail) {
          throw new ConnectError('down', Code.Unavailable);
        }
        return testUnit({ name: req.unit, description: 'Recovered' });
      },
    });
    expect(el.textContent).toContain(T.ladeFehlerTitel);
    expect(el.textContent).toContain(TEXTE.dienste.fehler.offline);
    expect(loaded).toEqual([]);

    shouldFail = false;
    const retry = [...el.querySelectorAll<HTMLButtonElement>('button')].find(
      (b) => b.textContent?.trim() === TEXTE.dienste.erneutLaden,
    )!;
    retry.click();
    await settle(fixture);
    expect(getCalls).toHaveLength(2);
    expect(el.textContent).toContain('Recovered');
    expect(loaded).toHaveLength(1);
  });

  it('reloads status and journal when unit, serverId, or revision changes', async () => {
    const { fixture, getCalls, journalCalls, followSignals, loaded } = await setup();
    expect(getCalls).toHaveLength(1);
    expect(followSignals[0].aborted).toBe(false);

    fixture.componentRef.setInput('unit', 'cron.service');
    await settle(fixture);
    expect(getCalls[1]).toEqual({ serverId: 'srv-1', unit: 'cron.service' });
    expect(journalCalls[1]).toEqual({ serverId: 'srv-1', unit: 'cron.service' });
    expect(followSignals[0].aborted).toBe(true);
    expect(loaded.at(-1)?.name).toBe('cron.service');

    fixture.componentRef.setInput('serverId', 'srv-2');
    await settle(fixture);
    expect(getCalls[2]).toEqual({ serverId: 'srv-2', unit: 'cron.service' });
    expect(journalCalls[2]).toEqual({ serverId: 'srv-2', unit: 'cron.service' });
    expect(followSignals[1].aborted).toBe(true);

    fixture.componentRef.setInput('revision', 1);
    await settle(fixture);
    expect(getCalls[3]).toEqual({ serverId: 'srv-2', unit: 'cron.service' });
    expect(loaded).toHaveLength(4);
    fixture.destroy();
  });

  it('emits closed on close button and aborts live follow on destroy', async () => {
    const { fixture, el, closed, followSignals } = await setup();
    el.querySelector<HTMLButtonElement>(`button[aria-label="${T.schliessen}"]`)!.click();
    expect(closed).toHaveBeenCalledTimes(1);

    fixture.destroy();
    expect(followSignals[0].aborted).toBe(true);
  });
});
