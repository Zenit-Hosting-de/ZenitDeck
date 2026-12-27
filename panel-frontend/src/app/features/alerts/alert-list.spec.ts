import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import {
  AlertService,
  AlertState,
  type Alert,
  type AlertSilence,
} from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { ServerSchema, ServerService, type Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { TEXTE } from '../../i18n/texte';
import { AckDialog } from './ack-dialog';
import { AlertList } from './alert-list';
import { AlertsLive } from './alerts-live';
import { SilenceDialog } from './silence-dialog';
import { buttonTexts, clickButton, settle, signIn } from './spec-helpers';
import { at, testAlert, testRule, testSilence } from './testing';

interface Options {
  role: Role;
  dialogResult?: unknown;
  openAlerts?: Alert[];
  resolvedAlerts?: Alert[];
  silences?: AlertSilence[];
  servers?: Server[];
  listError?: Error;
  deleteSilenceError?: Error;
  deferAlerts?: Promise<void>;
}

async function setup(options: Options) {
  const calls: string[] = [];
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = {
    open: vi.fn(() => ({ closed: of(options.dialogResult) })),
    confirm: vi.fn(() => of(true)),
  };
  let activeListError = options.listError;
  const transport = createRouterTransport((router) => {
    router.service(AlertService, {
      listAlerts: async (req) => {
        calls.push(`list:${req.states.join(',')}`);
        if (options.deferAlerts) {
          await options.deferAlerts;
        }
        if (activeListError) {
          throw activeListError;
        }
        return req.states.includes(AlertState.FIRING)
          ? {
              alerts: options.openAlerts ?? [
                testAlert({ id: 'a1' }),
                testAlert({ id: 'a2', serverId: 'srv-2', serverName: 'db-01', suppressed: true }),
              ],
            }
          : {
              alerts: options.resolvedAlerts ?? [
                testAlert({ id: 'r1', state: AlertState.RESOLVED, resolvedAt: at(-30) }),
              ],
            };
      },
      // eslint-disable-next-line require-yield
      async *watchAlerts() {
        throw new ConnectError('no streams in tests', Code.Unimplemented);
      },
      listRules: () => {
        calls.push('rules');
        return { rules: [testRule()] };
      },
      listSilences: () => {
        calls.push('silences');
        return {
          silences: options.silences ?? [
            testSilence({ startsAt: at(-(10 ** 7)), endsAt: at(10 ** 7) }),
          ],
        };
      },
      deleteSilence: (req) => {
        calls.push(`deleteSilence:${req.id}`);
        if (options.deleteSilenceError) {
          throw options.deleteSilenceError;
        }
        return {};
      },
    });
    router.service(ServerService, {
      listServers: () => ({ servers: options.servers ?? [] }),
    });
  });
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
    ],
  });
  signIn(options.role);
  const fixture = TestBed.createComponent(AlertList);
  if (options.deferAlerts) {
    fixture.detectChanges();
  } else {
    await settle(fixture);
  }
  return {
    fixture,
    el: fixture.nativeElement as HTMLElement,
    calls,
    toast,
    dialog,
    live: TestBed.inject(AlertsLive),
    clearListError: () => {
      activeListError = undefined;
    },
  };
}

const openRows = (el: HTMLElement) => [...el.querySelectorAll('[data-testid="alert-row"]')];

describe('AlertList', () => {
  it('shows firing and resolved alerts with severity, server, rule and value', async () => {
    const { el, calls } = await setup({ role: Role.READONLY });
    expect(calls).toContain(`list:${AlertState.FIRING}`);
    const rows = openRows(el);
    expect(rows).toHaveLength(2);
    expect(rows[0]?.textContent).toContain('Kritisch');
    expect(rows[0]?.textContent).toContain('web-01');
    expect(rows[0]?.textContent).toContain('CPU hoch');
    expect(rows[0]?.textContent).toContain('97,5\u00a0%');
    // The silenced alert shows "Stumm bis", the other suppressed one maintenance.
    expect(rows[0]?.textContent).toContain('Stumm bis');
    expect(rows[1]?.textContent).toContain('Wartung');
    expect(el.querySelectorAll('[data-testid="resolved-row"]')).toHaveLength(1);
    expect(el.querySelector('[data-testid="alerts-silences"]')).not.toBeNull();
  });

  it('shows skeleton rows while loading and empty states once loaded with no alerts', async () => {
    let finish!: () => void;
    const deferAlerts = new Promise<void>((resolve) => {
      finish = resolve;
    });
    const { el, fixture } = await setup({
      role: Role.READONLY,
      openAlerts: [],
      resolvedAlerts: [],
      silences: [],
      deferAlerts,
    });
    expect(el.querySelectorAll('z-skeleton').length).toBeGreaterThan(0);

    finish();
    await settle(fixture);
    expect(el.textContent).toContain(TEXTE.alarme.liste.leerAktivTitel);
    expect(el.textContent).toContain(TEXTE.alarme.liste.leerBehobenTitel);
    expect(el.querySelector('[data-testid="alerts-silences"]')).toBeNull();
  });

  it('shows an error alert on load failure and retries feed, silences, and rules', async () => {
    const { el, fixture, calls, live, clearListError } = await setup({
      role: Role.OPERATOR,
      listError: new ConnectError('down', Code.Unavailable),
    });
    expect(live.feed.error()).toBeDefined();
    expect(el.querySelector('z-alert')?.textContent).toContain(TEXTE.alarme.liste.ladeFehlerTitel);

    const beforeRules = calls.filter((c) => c === 'rules').length;
    const beforeSilences = calls.filter((c) => c === 'silences').length;
    clearListError();
    clickButton(el, TEXTE.alarme.liste.erneutLaden);
    await settle(fixture);

    expect(calls.filter((c) => c === 'rules').length).toBe(beforeRules + 1);
    expect(calls.filter((c) => c === 'silences').length).toBe(beforeSilences + 1);
    expect(openRows(el)).toHaveLength(2);
    expect(el.querySelector('z-alert')).toBeNull();
  });

  it('hides all actions for read-only users', async () => {
    const { el } = await setup({ role: Role.READONLY });
    const texts = buttonTexts(el);
    expect(texts.some((t) => t.includes('Bestätigen'))).toBe(false);
    expect(texts.some((t) => t.includes('Stummschalten'))).toBe(false);
    expect(texts.some((t) => t.includes('Beenden'))).toBe(false);
  });

  it.each([Role.OPERATOR, Role.ADMIN])(
    'lets %s acknowledge and ignores canceled AckDialog',
    async (role) => {
      const acked = testAlert({ id: 'a1', acknowledgedBy: 'ada', acknowledgedAt: at(0) });
      const { el, fixture, dialog, toast } = await setup({
        role,
        dialogResult: acked,
      });
      clickButton(el, 'Bestätigen: CPU hoch, web-01');
      await settle(fixture);
      expect(dialog.open).toHaveBeenCalledWith(AckDialog, {
        data: { alert: expect.objectContaining({ id: 'a1' }) },
      });
      expect(toast.success).toHaveBeenCalledWith('Alarm „CPU hoch“ wurde bestätigt');
      expect(openRows(el)[0]?.textContent).toContain('Bestätigt von ada');

      toast.success.mockClear();
      dialog.open.mockReturnValueOnce({ closed: of(undefined) });
      clickButton(el, 'Bestätigen: CPU hoch, db-01');
      await settle(fixture);
      expect(toast.success).not.toHaveBeenCalled();
    },
  );

  it('opens the silence dialog, ignores cancel, and reloads silences on confirm', async () => {
    const { el, fixture, dialog, calls, toast } = await setup({
      role: Role.OPERATOR,
      dialogResult: testSilence({ id: 's2', serverId: 'srv-2', endsAt: at(120) }),
    });
    const before = calls.filter((c) => c === 'silences').length;
    clickButton(el, 'Stummschalten: CPU hoch, db-01');
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(SilenceDialog, expect.anything());
    expect(calls.filter((c) => c === 'silences').length).toBe(before + 1);

    toast.success.mockClear();
    dialog.open.mockReturnValueOnce({ closed: of(undefined) });
    clickButton(el, 'Stummschalten: CPU hoch, db-01');
    await settle(fixture);
    expect(toast.success).not.toHaveBeenCalled();
    expect(calls.filter((c) => c === 'silences').length).toBe(before + 1);
  });

  it('ends a silence and reports delete errors without keeping busy state', async () => {
    const ok = await setup({ role: Role.OPERATOR });
    clickButton(ok.el, 'Stummschaltung aufheben: CPU hoch, web-01');
    await settle(ok.fixture);
    expect(ok.calls).toContain('deleteSilence:s1');
    expect(ok.toast.success).toHaveBeenCalledWith('Stummschaltung wurde beendet');

    TestBed.resetTestingModule();
    const fail = await setup({
      role: Role.OPERATOR,
      deleteSilenceError: new ConnectError('nope', Code.PermissionDenied),
    });
    clickButton(fail.el, 'Stummschaltung aufheben: CPU hoch, web-01');
    await settle(fail.fixture);
    expect(fail.toast.error).toHaveBeenCalledWith(
      `${TEXTE.alarme.fehler.keineBerechtigung} (nope)`,
      { title: TEXTE.alarme.stummschaltungen.fehler },
    );
    const list = fail.fixture.componentInstance as unknown as { isBusy(id: string): boolean };
    expect(list.isBusy('s1')).toBe(false);
  });

  it('resolves silence target labels and drops expired silences when the 30s timer ticks', async () => {
    vi.useFakeTimers();
    try {
      const base = new Date('2026-12-07T12:00:00Z');
      vi.setSystemTime(base);
      const { AlertsApi } = await import('./alerts-api');
      const { ALERTS_SETTINGS, DEFAULT_ALERTS_SETTINGS } = await import('./alerts-settings');
      const { ServerApi } = await import('../../core/api/server-api');
      const apiStub = {
        listAlerts: vi.fn(async () => []),
        watchAlerts: vi.fn(() => ({
          // eslint-disable-next-line require-yield
          async *[Symbol.asyncIterator]() {
            throw new ConnectError('no streams', Code.Unimplemented);
          },
        })),
        listRules: vi.fn(async () => [testRule()]),
        listSilences: vi.fn(async () => [
          testSilence({
            id: 's-exp',
            ruleId: 'r-cpu',
            serverId: 'srv-1',
            endsAt: timestampFromDate(new Date(base.getTime() + 20_000)),
          }),
          testSilence({
            id: 's-wide',
            ruleId: '',
            serverId: '',
            endsAt: timestampFromDate(new Date(base.getTime() + 3_600_000)),
          }),
        ]),
      };
      const serverApiStub = {
        listServers: vi.fn(async () => [create(ServerSchema, { id: 'srv-1', name: 'web-01' })]),
      };

      TestBed.configureTestingModule({
        providers: [
          provideRouter([]),
          { provide: AlertsApi, useValue: apiStub },
          { provide: ServerApi, useValue: serverApiStub },
          {
            provide: ALERTS_SETTINGS,
            useValue: {
              ...DEFAULT_ALERTS_SETTINGS,
              pollIntervalMs: 600_000,
              streamRetryMs: 600_000,
            },
          },
          { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn() } },
          {
            provide: ZDialog,
            useValue: {
              open: vi.fn(() => ({ closed: of(undefined) })),
              confirm: vi.fn(() => of(true)),
            },
          },
        ],
      });
      signIn(Role.READONLY);
      const fixture = TestBed.createComponent(AlertList);
      fixture.detectChanges();
      for (let i = 0; i < 10; i++) {
        await Promise.resolve();
      }
      fixture.detectChanges();

      const el = fixture.nativeElement as HTMLElement;
      expect(el.textContent).toContain('CPU hoch auf web-01');
      expect(el.textContent).toContain('alle Regeln auf allen Servern');

      await vi.advanceTimersByTimeAsync(30_000);
      fixture.detectChanges();
      expect(el.textContent).not.toContain('CPU hoch auf web-01');
      expect(el.textContent).toContain('alle Regeln auf allen Servern');

      const live = TestBed.inject(AlertsLive);
      fixture.destroy();
      expect(live.feed.running).toBe(false);
    } finally {
      vi.useRealTimers();
    }
  });
});

