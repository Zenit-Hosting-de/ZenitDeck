import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate, type Timestamp } from '@bufbuild/protobuf/wkt';
import { createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { MaintenanceService } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { MaintenanceToggle } from './maintenance-toggle';
import { buttonByText, label, settle } from './spec-helpers';
import { TEXTE } from '../../i18n/texte';

const W = TEXTE.cluster.wartung;
const HOUR = 3_600_000;

async function setup(opts: { untilMs?: number; role?: Role; choice?: { until: Date; reason: string } }) {
  const calls: string[] = [];
  let windows: { serverId: string; until?: Timestamp; reason: string; setBy: string }[] =
    opts.untilMs === undefined
      ? []
      : [{ serverId: 'srv-1', until: timestampFromDate(new Date(Date.now() + opts.untilMs)), reason: 'Kernel', setBy: 'ada' }];
  const transport = createRouterTransport((router) =>
    router.service(MaintenanceService, {
      listMaintenance: () => ({ windows }),
      setMaintenance: (req) => {
        calls.push(`set:${req.serverId}:${req.reason}`);
        windows = [{ serverId: req.serverId, until: req.until, reason: req.reason, setBy: 'ada' }];
        return { window: windows[0] };
      },
      clearMaintenance: (req) => {
        calls.push(`clear:${req.serverId}`);
        windows = [];
        return {};
      },
    }),
  );
  const dialog = { open: vi.fn(() => ({ closed: of(opts.choice) })), confirm: vi.fn(() => of(true)) };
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
  fixture.componentRef.setInput('serverName', 'web-01');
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

  it('does nothing when the dialog is cancelled', async () => {
    const { el, fixture, calls } = await setup({});
    buttonByText(el, W.starten).click();
    await settle(fixture);
    expect(calls).toEqual([]);
  });

  it('ends maintenance after confirmation', async () => {
    const { el, fixture, calls, state } = await setup({ untilMs: HOUR });
    buttonByText(el, W.beenden).click();
    await settle(fixture);
    expect(calls).toEqual(['clear:srv-1']);
    expect(state()).toContain(W.inaktiv);
  });

  it('is read-only for viewers', async () => {
    const { buttons } = await setup({ untilMs: HOUR, role: Role.READONLY });
    expect(buttons()).toEqual([]);
  });
});
