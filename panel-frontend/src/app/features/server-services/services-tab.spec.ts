import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of, Subject } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { UnitOperation } from '../../../gen/zenitdeck/agent/v1/services_pb';
import { create } from '@bufbuild/protobuf';
import { CapabilitiesSchema } from '../../../gen/zenitdeck/agent/v1/agent_pb';
import { ServerSchema, ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { ServiceUnitService } from '../../../gen/zenitdeck/api/v1/services_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { DEFAULT_SERVICES_SETTINGS, SERVICES_SETTINGS } from './services-settings';
import { ServicesTab } from './services-tab';
import { testEntry, testUnit } from './testing';
import type { UnitRow } from './unit-rows';
import { TEXTE } from '../../i18n/texte';

const UNITS = [
  testUnit({ name: 'nginx.service', description: 'Web server' }),
  testUnit({ name: 'cron.service', description: 'Jobs', activeState: 'failed', subState: 'failed' }),
  testUnit({ name: 'apt-daily.timer', description: 'Daily apt', activeState: 'inactive', subState: 'dead', unitFileState: 'disabled' }),
];

interface Setup {
  canWrite?: boolean;
  confirm?: boolean;
  controlError?: ConnectError;
  controlHandler?: (req: { unit: string; op: UnitOperation }) => Promise<ReturnType<typeof testUnit>>;
  units?: ReturnType<typeof testUnit>[];
  /** Capability "services" the agent announced; undefined: never connected. */
  services?: boolean;
  /** GetServer fails with this error. */
  serverError?: ConnectError;
  unitListRefreshMs?: number;
  skipSettle?: boolean;
}

async function setup(options: Setup = {}) {
  const calls: unknown[] = [];
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = { confirm: vi.fn(() => of(options.confirm ?? true)) };
  const transport = createRouterTransport((router) => {
    router.service(ServerService, {
      getServer: (req) => {
        if (options.serverError) {
          throw options.serverError;
        }
        return {
          server: create(ServerSchema, {
            id: req.id,
            name: 'web-01',
            capabilities:
              options.services === undefined
                ? undefined
                : create(CapabilitiesSchema, { services: options.services }),
          }),
        };
      },
    });
    router.service(ServiceUnitService, {
      listUnits: (req) => {
        calls.push({ list: req.serverId });
        return { units: options.units ?? UNITS };
      },
      getUnit: (req) => {
        calls.push({ get: req.unit });
        return { unit: testUnit({ name: req.unit, memoryBytes: 4096n, restarts: 2 }) };
      },
      controlUnit: async (req) => {
        calls.push({ control: req.unit, op: req.op });
        if (options.controlHandler) {
          return { unit: await options.controlHandler({ unit: req.unit, op: req.op }) };
        }
        if (options.controlError) {
          throw options.controlError;
        }
        return { unit: testUnit({ name: req.unit, activeState: 'inactive', subState: 'dead' }) };
      },
      queryJournal: (req) => {
        calls.push({ journal: req.unit });
        return { entries: [testEntry(1)], nextCursor: 'c1', truncated: false };
      },
      // eslint-disable-next-line require-yield
      async *followJournal(req) {
        calls.push({ follow: req.unit });
        throw new ConnectError('no streams in tests', Code.Unimplemented);
      },
    });
  });
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
      {
        provide: SERVICES_SETTINGS,
        useValue: { ...DEFAULT_SERVICES_SETTINGS, unitListRefreshMs: options.unitListRefreshMs ?? 0 },
      },
    ],
  });
  const fixture = TestBed.createComponent(ServicesTab);
  fixture.componentRef.setInput('serverId', 'srv-1');
  fixture.componentRef.setInput('canWrite', options.canWrite ?? true);
  if (options.skipSettle) {
    fixture.detectChanges();
  } else {
    await settle(fixture);
  }
  return { fixture, el: fixture.nativeElement as HTMLElement, calls, toast, dialog };
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 3; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

const rowNames = (el: HTMLElement) =>
  [...el.querySelectorAll('tbody tr td:first-child')].map((td) => td.textContent?.trim());

function row(fixture: ComponentFixture<ServicesTab>, name: string): UnitRow {
  const tab = fixture.componentInstance as unknown as { rows: () => UnitRow[] };
  const found = tab.rows().find((r) => r.name === name);
  if (!found) {
    throw new Error(`no row ${name}`);
  }
  return found;
}

describe('ServicesTab', () => {
  describe('capability "services"', () => {
    const cases: { name: string; setup: Setup; loads: boolean }[] = [
      { name: 'enabled', setup: { services: true }, loads: true },
      { name: 'disabled by the agent policy', setup: { services: false }, loads: false },
      { name: 'unknown (agent never connected)', setup: {}, loads: true },
      {
        name: 'unknown (server not loadable)',
        setup: { serverError: new ConnectError('down', Code.Unavailable) },
        loads: true,
      },
    ];
    for (const c of cases) {
      it(c.name, async () => {
        const { el, fixture, calls } = await setup({ canWrite: true, ...c.setup });
        const policy = el.querySelector('[data-testid="services-policy"]');
        if (c.loads) {
          expect(calls).toEqual([{ list: 'srv-1' }]);
          expect(policy).toBeNull();
          expect(rowNames(el)).toHaveLength(3);
          const actions = `[aria-label="${TEXTE.dienste.aktionenFuer('nginx.service')}"]`;
          expect(el.querySelector(actions)).not.toBeNull();
          return;
        }
        expect(policy?.textContent).toContain(TEXTE.dienste.deaktiviertTitel);
        expect(policy?.textContent).toContain('policy.services');
        expect(el.querySelector('table')).toBeNull();
        expect(el.querySelector('#services-search')).toBeNull();
        expect(el.querySelectorAll('button')).toHaveLength(0);
        (fixture.componentInstance as unknown as { refresh: () => void }).refresh();
        await settle(fixture);
        expect(calls).toEqual([]);
      });
    }
  });

  it('lists the units sorted by name with state and autostart', async () => {
    const { el, calls } = await setup();
    expect(calls).toEqual([{ list: 'srv-1' }]);
    expect(rowNames(el)).toEqual(['apt-daily.timer', 'cron.service', 'nginx.service']);
    expect(el.textContent).toContain('Fehlgeschlagen');
    expect(el.textContent).toContain('Aktiv (running)');
    expect(el.textContent).toContain('Deaktiviert');
    expect(el.querySelector('[data-testid="units-count"]')?.textContent).toContain('3 Units');
  });

  it('filters by state and offers a reset when nothing matches', async () => {
    const { el, fixture } = await setup();
    const segment = [...el.querySelectorAll<HTMLButtonElement>('z-segment button')];
    segment.find((b) => b.textContent?.trim() === TEXTE.dienste.filter.fehlgeschlagen)?.click();
    fixture.detectChanges();
    expect(rowNames(el)).toEqual(['cron.service']);
    expect(el.querySelector('[data-testid="units-count"]')?.textContent).toContain('1 von 3 Units');

    const input = el.querySelector<HTMLInputElement>('#services-search');
    if (!input) {
      throw new Error('no search');
    }
    input.value = 'nginx';
    input.dispatchEvent(new Event('input'));
    await new Promise((r) => setTimeout(r, 250));
    await settle(fixture);
    expect(rowNames(el)).toEqual([]);
    expect(el.textContent).toContain(TEXTE.dienste.keinTrefferTitel);
    [...el.querySelectorAll<HTMLButtonElement>('button')]
      .find((b) => b.textContent?.trim() === TEXTE.dienste.filterZuruecksetzen)
      ?.click();
    fixture.detectChanges();
    expect(rowNames(el)).toHaveLength(3);
  });

  it('hides the row actions without write permission', async () => {
    const { el } = await setup({ canWrite: false });
    expect(el.querySelector(`[aria-label="${TEXTE.dienste.aktionenFuer('nginx.service')}"]`)).toBeNull();
  });

  it('opens the row menu with the operations of the unit', async () => {
    const { el, fixture } = await setup();
    el.querySelector<HTMLButtonElement>(`[aria-label="${TEXTE.dienste.aktionenFuer('nginx.service')}"]`)?.click();
    fixture.detectChanges();
    const items = [...document.querySelectorAll('[role="menuitem"]')].map((i) => i.textContent?.trim());
    expect(items).toEqual(['restart_altNeu starten', 'syncNeu laden', 'stopStoppen', 'toggle_offAutostart deaktivieren']);
  });

  it('confirms a stop, runs it and reports success', async () => {
    const { fixture, calls, toast, dialog } = await setup();
    await fixture.componentInstance.run(row(fixture, 'nginx.service'), 'stop');
    await settle(fixture);
    expect(dialog.confirm).toHaveBeenCalledWith(
      expect.objectContaining({ title: TEXTE.dienste.bestaetigen.stopTitel('nginx.service'), danger: true }),
    );
    expect(calls).toContainEqual({ control: 'nginx.service', op: UnitOperation.STOP });
    expect(toast.success).toHaveBeenCalledWith(TEXTE.dienste.erfolg.stop('nginx.service'));
    expect(row(fixture, 'nginx.service').activeState).toBe('inactive');
  });

  it.each([
    { op: 'stop' as const },
    { op: 'disable' as const },
  ])('does nothing when $op is not confirmed', async ({ op }) => {
    const { fixture, calls, toast } = await setup({ confirm: false });
    await fixture.componentInstance.run(row(fixture, 'nginx.service'), op);
    expect(calls).toEqual([{ list: 'srv-1' }]);
    expect(toast.success).not.toHaveBeenCalled();
  });

  it('starts without confirmation', async () => {
    const { fixture, calls, dialog } = await setup();
    await fixture.componentInstance.run(row(fixture, 'apt-daily.timer'), 'start');
    expect(dialog.confirm).not.toHaveBeenCalled();
    expect(calls).toContainEqual({ control: 'apt-daily.timer', op: UnitOperation.START });
  });

  it.each([
    { code: Code.Unavailable, message: TEXTE.dienste.fehler.offline },
    { code: Code.FailedPrecondition, message: TEXTE.dienste.fehler.abgelehnt },
    { code: Code.PermissionDenied, message: TEXTE.dienste.fehler.keineBerechtigung },
  ])('maps a failed operation ($code) to an error toast', async ({ code, message }) => {
    const { fixture, toast } = await setup({ controlError: new ConnectError('x', code) });
    await fixture.componentInstance.run(row(fixture, 'nginx.service'), 'restart');
    expect(toast.error).toHaveBeenCalledWith(message, {
      title: TEXTE.dienste.fehlerTitel.restart('nginx.service'),
    });
  });

  it('opens the unit details with status and journal and takes over the details', async () => {
    const { el, fixture, calls } = await setup();
    el.querySelector<HTMLButtonElement>(`[aria-label="${TEXTE.dienste.detailsOeffnen('nginx.service')}"]`)?.click();
    await settle(fixture);
    await settle(fixture);
    expect(calls).toContainEqual({ get: 'nginx.service' });
    expect(calls).toContainEqual({ journal: 'nginx.service' });
    const detail = el.querySelector('[data-testid="unit-detail"]');
    expect(detail?.textContent).toContain(TEXTE.dienste.detail.statusTitel('nginx.service'));
    expect(detail?.textContent).toContain('line 1');
    expect(row(fixture, 'nginx.service').restartsText).toBe('2');

    el.querySelector<HTMLButtonElement>(`[aria-label="${TEXTE.dienste.detail.schliessen}"]`)?.click();
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="unit-detail"]')).toBeNull();
  });

  it('shows a load error with the offline text', async () => {
    TestBed.resetTestingModule();
    const transport = createRouterTransport((router) =>
      router.service(ServiceUnitService, {
        listUnits: () => {
          throw new ConnectError('not connected', Code.Unavailable);
        },
      }),
    );
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: SERVICES_SETTINGS, useValue: { ...DEFAULT_SERVICES_SETTINGS, unitListRefreshMs: 0 } },
      ],
    });
    const fixture = TestBed.createComponent(ServicesTab);
    fixture.componentRef.setInput('serverId', 'srv-1');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(el.textContent).toContain(TEXTE.dienste.ladeFehlerTitel);
    expect(el.textContent).toContain(TEXTE.dienste.fehler.offline);
  });

  it('resets selected unit detail and ignores stale run after serverId changes', async () => {
    const { fixture, el, calls, dialog, toast } = await setup();
    el.querySelector<HTMLButtonElement>(`[aria-label="${TEXTE.dienste.detailsOeffnen('nginx.service')}"]`)?.click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="unit-detail"]')).not.toBeNull();

    const confirm$ = new Subject<boolean>();
    dialog.confirm.mockReturnValue(confirm$.asObservable());

    const runPromise = fixture.componentInstance.run(row(fixture, 'nginx.service'), 'stop');
    fixture.componentRef.setInput('serverId', 'srv-2');
    await settle(fixture);
    expect(el.querySelector('[data-testid="unit-detail"]')).toBeNull();

    confirm$.next(true);
    confirm$.complete();
    await runPromise;
    await settle(fixture);
    expect(calls.some((c) => typeof c === 'object' && c !== null && 'control' in c)).toBe(false);
    expect(toast.success).not.toHaveBeenCalled();
  });

  it('shows empty state when no units exist and validates over-long search', async () => {
    const empty = await setup({ units: [] });
    expect(empty.el.textContent).toContain(TEXTE.dienste.leerTitel);

    TestBed.resetTestingModule();
    const { fixture, el } = await setup();
    const input = el.querySelector<HTMLInputElement>('#services-search')!;
    input.value = 'x'.repeat(DEFAULT_SERVICES_SETTINGS.searchMaxLength + 1);
    input.dispatchEvent(new Event('input'));
    input.dispatchEvent(new Event('blur'));
    await new Promise((r) => setTimeout(r, 250));
    await settle(fixture);
    expect(el.textContent).toContain(TEXTE.dienste.sucheZuLang(DEFAULT_SERVICES_SETTINGS.searchMaxLength));
    expect(rowNames(el)).toHaveLength(3);
  });

  it('confirms disable, bumps detail revision on selected unit control, and ignores stale in-flight control', async () => {
    let resolveControl!: (u: ReturnType<typeof testUnit>) => void;
    const { fixture, el, calls, dialog, toast } = await setup({
      controlHandler: (req) => {
        if (req.op === UnitOperation.RELOAD) {
          return new Promise((r) => {
            resolveControl = r;
          });
        }
        return Promise.resolve(testUnit({ name: req.unit, unitFileState: 'disabled' }));
      },
    });
    el.querySelector<HTMLButtonElement>(`[aria-label="${TEXTE.dienste.detailsOeffnen('nginx.service')}"]`)?.click();
    await settle(fixture);
    const getBefore = calls.filter((c) => typeof c === 'object' && c !== null && 'get' in c).length;

    await fixture.componentInstance.run(row(fixture, 'nginx.service'), 'disable');
    await settle(fixture);
    expect(dialog.confirm).toHaveBeenCalledWith(
      expect.objectContaining({ title: TEXTE.dienste.bestaetigen.disableTitel('nginx.service'), danger: true }),
    );
    expect(calls.filter((c) => typeof c === 'object' && c !== null && 'get' in c).length).toBeGreaterThan(getBefore);
    expect(toast.success).toHaveBeenCalledWith(TEXTE.dienste.erfolg.disable('nginx.service'));

    toast.success.mockClear();
    const pendingReload = fixture.componentInstance.run(row(fixture, 'nginx.service'), 'reload');
    fixture.componentRef.setInput('serverId', 'srv-2');
    await settle(fixture);
    resolveControl(testUnit({ name: 'nginx.service', activeState: 'active' }));
    await pendingReload;
    await settle(fixture);
    expect(toast.success).not.toHaveBeenCalled();
  });

  it('refreshes on visible interval and clears the timer on destroy', async () => {
    vi.useFakeTimers();
    try {
      const { fixture, el, calls } = await setup({
        unitListRefreshMs: 5000,
        services: true,
        skipSettle: true,
      });
      const flush = async () => {
        for (let i = 0; i < 12; i++) {
          await Promise.resolve();
          fixture.detectChanges();
        }
      };
      await vi.advanceTimersByTimeAsync(0);
      await flush();
      expect(rowNames(el)).toHaveLength(3);
      const initial = calls.filter((c) => typeof c === 'object' && c !== null && 'list' in c).length;

      await vi.advanceTimersByTimeAsync(5000);
      await flush();
      const afterTick = calls.filter((c) => typeof c === 'object' && c !== null && 'list' in c).length;
      expect(afterTick).toBeGreaterThan(initial);

      fixture.destroy();
      await vi.advanceTimersByTimeAsync(15000);
      expect(calls.filter((c) => typeof c === 'object' && c !== null && 'list' in c).length).toBe(afterTick);
    } finally {
      vi.useRealTimers();
    }
  });
});
