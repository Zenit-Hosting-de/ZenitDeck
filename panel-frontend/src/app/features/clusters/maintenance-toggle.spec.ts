import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate, type Timestamp } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { MaintenanceService } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { MaintenanceDialog } from './maintenance-dialog';
import { MaintenanceToggle } from './maintenance-toggle';
import { buttonByText, label, settle } from './spec-helpers';
import { TEXTE } from '../../i18n/texte';

const W = TEXTE.cluster.wartung;
const HOUR = 3_600_000;

async function setup(opts: {
  untilMs?: number;
  role?: Role;
  choice?: { until: Date; reason: string };
  confirm?: boolean;
  serverName?: string;
  failList?: boolean;
  failSet?: boolean;
  failClear?: boolean;
}) {
  const calls: string[] = [];
  let windows: { serverId: string; until?: Timestamp; reason: string; setBy: string }[] =
    opts.untilMs === undefined
      ? []
      : [{ serverId: 'srv-1', until: timestampFromDate(new Date(Date.now() + opts.untilMs)), reason: 'Kernel', setBy: 'ada' }];
  const transport = createRouterTransport((router) =>
    router.service(MaintenanceService, {
      listMaintenance: () => {
        if (opts.failList) {
          throw new ConnectError('unavailable', Code.Unavailable);
        }
        return { windows };
      },
      setMaintenance: (req) => {
        if (opts.failSet) {
          throw new ConnectError('denied', Code.PermissionDenied);
        }
        calls.push(`set:${req.serverId}:${req.reason}`);
        windows = [{ serverId: req.serverId, until: req.until, reason: req.reason, setBy: 'ada' }];
        return { window: windows[0] };
      },
      clearMaintenance: (req) => {
        if (opts.failClear) {
          throw new ConnectError('failed', Code.Internal);
        }
        calls.push(`clear:${req.serverId}`);
        windows = [];
        return {};
      },
    }),
  );
  const dialog = {
    open: vi.fn(() => ({ closed: of(opts.choice) })),
    confirm: vi.fn(() => of(opts.confirm ?? true)),
  };
  const toast = { success: vi.fn(), error: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
    ],
  });
  TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role: opts.role ?? Role.OPERATOR }));
  const fixture = TestBed.createComponent(MaintenanceToggle);
  fixture.componentRef.setInput('serverId', 'srv-1');
  fixture.componentRef.setInput('serverName', opts.serverName ?? 'web-01');
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const state = () => label(el.querySelector('[data-testid="maintenance-state"]')!);
  const buttons = () => [...el.querySelectorAll('button')].map(label);
  return { fixture, el, calls, dialog, toast, state, buttons };
}

describe('MaintenanceToggle', () => {
  it.each([
    { name: 'no window', untilMs: undefined, active: false },
    { name: 'an expired window', untilMs: -HOUR, active: false },
    { name: 'a running window', untilMs: HOUR, active: true },
  ])('shows $name', async ({ untilMs, active }) => {
    const { el, state, buttons } = await setup({ untilMs });
    expect(state()).toContain(active ? W.aktiv : W.inaktiv);
    expect(el.querySelector('[data-testid="maintenance-reason"]')?.textContent?.trim()).toBe(
      active ? 'Kernel' : undefined,
    );
    expect(buttons()).toEqual(active ? [W.aendern, W.beenden] : [W.starten]);
  });

  it('starts maintenance with the chosen window', async () => {
    const until = new Date(Date.now() + 2 * HOUR);
    const { el, fixture, calls, dialog, toast, state } = await setup({ choice: { until, reason: 'RAID' } });
    buttonByText(el, W.starten).click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalled();
    expect(calls).toEqual(['set:srv-1:RAID']);
    expect(toast.success).toHaveBeenCalled();
    expect(state()).toContain(W.aktiv);
  });

  it('passes existing window values when editing and falls back to generic serverName', async () => {
    const { el, fixture, dialog } = await setup({ untilMs: HOUR, serverName: '' });
    buttonByText(el, W.aendern).click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(MaintenanceDialog, {
      data: expect.objectContaining({ serverName: W.dieserServer, reason: 'Kernel', until: expect.any(Date) }),
    });
  });

  it('does nothing when the dialog or confirm is cancelled', async () => {
    const cancelledStart = await setup({});
    buttonByText(cancelledStart.el, W.starten).click();
    await settle(cancelledStart.fixture);
    expect(cancelledStart.calls).toEqual([]);

    TestBed.resetTestingModule();
    const cancelledEnd = await setup({ untilMs: HOUR, confirm: false });
    buttonByText(cancelledEnd.el, W.beenden).click();
    await settle(cancelledEnd.fixture);
    expect(cancelledEnd.calls).toEqual([]);
  });

  it('ends maintenance after confirmation', async () => {
    const { el, fixture, calls, state } = await setup({ untilMs: HOUR });
    buttonByText(el, W.beenden).click();
    await settle(fixture);
    expect(calls).toEqual(['clear:srv-1']);
    expect(state()).toContain(W.inaktiv);
  });

  it('shows load error and toasts on set/clear API errors', async () => {
    const loadFailed = await setup({ failList: true });
    expect(loadFailed.el.textContent).toContain(W.ladeFehler);

    TestBed.resetTestingModule();
    const setFailed = await setup({
      failSet: true,
      choice: { until: new Date(Date.now() + 2 * HOUR), reason: 'RAID' },
    });
    buttonByText(setFailed.el, W.starten).click();
    await settle(setFailed.fixture);
    expect(setFailed.toast.error).toHaveBeenCalledWith(expect.any(String), { title: W.fehlerTitel });

    TestBed.resetTestingModule();
    const clearFailed = await setup({ untilMs: HOUR, failClear: true });
    buttonByText(clearFailed.el, W.beenden).click();
    await settle(clearFailed.fixture);
    expect(clearFailed.toast.error).toHaveBeenCalledWith(expect.any(String), { title: W.fehlerTitel });
  });

  it('switches displayed window when serverId input changes', async () => {
    const { fixture, state } = await setup({ untilMs: HOUR });
    expect(state()).toContain(W.aktiv);
    fixture.componentRef.setInput('serverId', 'srv-2');
    await settle(fixture);
    expect(state()).toContain(W.inaktiv);
  });

  it.each([
    { role: Role.ADMIN, writable: true },
    { role: Role.OPERATOR, writable: true },
    { role: Role.READONLY, writable: false },
  ])('gates actions by role $role', async ({ role, writable }) => {
    const { buttons } = await setup({ untilMs: HOUR, role });
    expect(buttons().length > 0).toBe(writable);
  });
});
