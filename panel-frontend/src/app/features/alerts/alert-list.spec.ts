import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { AlertService, AlertState } from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { AckDialog } from './ack-dialog';
import { AlertList } from './alert-list';
import { SilenceDialog } from './silence-dialog';
import { buttonTexts, clickButton, settle, signIn } from './spec-helpers';
import { at, testAlert, testRule, testSilence } from './testing';

interface Options {
  role: Role;
  dialogResult?: unknown;
}

async function setup(options: Options) {
  const calls: string[] = [];
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = {
    open: vi.fn(() => ({ closed: of(options.dialogResult) })),
    confirm: vi.fn(() => of(true)),
  };
  const transport = createRouterTransport((router) => {
    router.service(AlertService, {
      listAlerts: (req) => {
        calls.push(`list:${req.states.join(',')}`);
        return req.states.includes(AlertState.FIRING)
          ? {
              alerts: [
                testAlert({ id: 'a1' }),
                testAlert({ id: 'a2', serverId: 'srv-2', serverName: 'db-01', suppressed: true }),
              ],
            }
          : { alerts: [testAlert({ id: 'r1', state: AlertState.RESOLVED, resolvedAt: at(-30) })] };
      },
      // eslint-disable-next-line require-yield
      async *watchAlerts() {
        throw new ConnectError('no streams in tests', Code.Unimplemented);
      },
      listRules: () => ({ rules: [testRule()] }),
      listSilences: () => {
        calls.push('silences');
        return { silences: [testSilence({ startsAt: at(-(10 ** 7)), endsAt: at(10 ** 7) })] };
      },
      deleteSilence: (req) => {
        calls.push(`deleteSilence:${req.id}`);
        return {};
      },
    });
    router.service(ServerService, { listServers: () => ({ servers: [] }) });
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
  await settle(fixture);
  return { fixture, el: fixture.nativeElement as HTMLElement, calls, toast, dialog };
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
    expect(rows[0]?.textContent).toContain('97,5 %');
    // The silenced alert shows "Stumm bis", the other suppressed one maintenance.
    expect(rows[0]?.textContent).toContain('Stumm bis');
    expect(rows[1]?.textContent).toContain('Wartung');
    expect(el.querySelectorAll('[data-testid="resolved-row"]')).toHaveLength(1);
    expect(el.querySelector('[data-testid="alerts-silences"]')).not.toBeNull();
  });

  it('hides all actions for read-only users', async () => {
    const { el } = await setup({ role: Role.READONLY });
    const texts = buttonTexts(el);
    expect(texts.some((t) => t.includes('Bestätigen'))).toBe(false);
    expect(texts.some((t) => t.includes('Stummschalten'))).toBe(false);
    expect(texts.some((t) => t.includes('Beenden'))).toBe(false);
  });

  it('lets operators acknowledge and takes over the result', async () => {
    const acked = testAlert({ id: 'a1', acknowledgedBy: 'ada', acknowledgedAt: at(0) });
    const { el, fixture, dialog, toast } = await setup({
      role: Role.OPERATOR,
      dialogResult: acked,
    });
    clickButton(el, 'Bestätigen: CPU hoch, web-01');
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(AckDialog, {
      data: { alert: expect.objectContaining({ id: 'a1' }) },
    });
    expect(toast.success).toHaveBeenCalledWith('Alarm „CPU hoch“ wurde bestätigt');
    expect(openRows(el)[0]?.textContent).toContain('Bestätigt von ada');
  });

  it('opens the silence dialog and reloads the silences', async () => {
    const { el, fixture, dialog, calls } = await setup({
      role: Role.OPERATOR,
      dialogResult: testSilence({ id: 's2', serverId: 'srv-2', endsAt: at(120) }),
    });
    const before = calls.filter((c) => c === 'silences').length;
    clickButton(el, 'Stummschalten: CPU hoch, db-01');
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(SilenceDialog, expect.anything());
    expect(calls.filter((c) => c === 'silences').length).toBe(before + 1);
  });

  it('ends a silence', async () => {
    const { el, fixture, calls, toast } = await setup({ role: Role.OPERATOR });
    clickButton(el, 'Stummschaltung aufheben: CPU hoch, web-01');
    await settle(fixture);
    expect(calls).toContain('deleteSilence:s1');
    expect(toast.success).toHaveBeenCalledWith('Stummschaltung wurde beendet');
  });
});
