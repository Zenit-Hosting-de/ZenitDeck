import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { CephOsdOp, type PluginStatus } from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { SessionStore } from '../../core/auth/session-store';
import { settle } from '../clusters/spec-helpers';
import { CephPluginStatus } from './ceph-status';
import type { PluginActionResult } from './cluster-plugins-api';
import { OsdActionDialog } from './osd-action-dialog';
import { cephStatus, pveStatus } from './testing';
import { TEXTE } from '../../i18n/texte';

const L = TEXTE.clusterPlugins.ceph;

interface Options {
  role?: Role;
  dialogResult?: PluginActionResult;
}

function setup(status: PluginStatus, options: Options = {}) {
  const dialog = { open: vi.fn(() => ({ closed: of(options.dialogResult) })) };
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
    ],
  });
  TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role: options.role ?? Role.OPERATOR }));
  const fixture = TestBed.createComponent(CephPluginStatus);
  const changed: PluginActionResult[] = [];
  fixture.componentInstance.changed.subscribe((res) => changed.push(res));
  fixture.componentRef.setInput('status', status);
  fixture.detectChanges();
  const el = fixture.nativeElement as HTMLElement;
  const text = (testId: string) =>
    el.querySelector(`[data-testid="${testId}"]`)?.textContent?.replace(/\s+/g, ' ').trim() ?? '';
  const byLabel = (label: string) => el.querySelector<HTMLButtonElement>(`button[aria-label="${label}"]`);
  const osdRows = () => [...el.querySelectorAll<HTMLTableRowElement>('[data-testid="ceph-osd"]')];
  return { fixture, el, dialog, toast, changed, text, byLabel, osdRows };
}

describe('CephPluginStatus', () => {
  it('renders nothing when detail is not ceph', () => {
    const { el } = setup(pveStatus());
    expect(el.querySelector('[data-testid="ceph-summary"]')).toBeNull();
    expect(el.querySelector('[data-testid="ceph-osd"]')).toBeNull();
  });

  it('shows health summary, checks with severity badges, and formatted PG states', () => {
    const status = cephStatus({
      detail: {
        case: 'ceph',
        value: {
          fsid: 'fsid-1',
          health: 'HEALTH_ERR',
          checks: [
            { code: 'MON_DOWN', severity: 'HEALTH_ERR', summary: '1/3 mons down' },
            { code: 'PG_DEGRADED', severity: 'HEALTH_WARN', summary: 'degraded pgs' },
            { code: 'CUSTOM_INFO', severity: 'INFO', summary: 'info note' },
          ],
          mons: 3,
          quorumNames: ['mon1', 'mon2'],
          osdsTotal: 3,
          osdsUp: 2,
          osdsIn: 2,
          pgsTotal: 1024n,
          pgStates: [
            { state: 'active+clean', count: 1000n },
            { state: 'degraded', count: 24n },
          ],
          bytesUsed: 0n,
          bytesAvail: 0n,
          bytesTotal: 0n,
          osds: [],
        },
      },
    });
    const { el, text } = setup(status);
    expect(text('ceph-summary')).toContain('HEALTH_ERR');
    expect(text('ceph-summary')).toContain(L.monsWert(2, 3));
    expect(text('ceph-summary')).toContain(L.osdsWert(2, 2, 3));
    expect(text('ceph-summary')).toContain('1.024');
    expect(text('ceph-summary')).toContain('1.000 active+clean · 24 degraded');
    expect(text('ceph-health')).toBe('HEALTH_ERR');
    const checks = [...el.querySelectorAll('[data-testid="ceph-check"]')];
    expect(checks).toHaveLength(3);
    expect(checks[0].textContent).toContain('MON_DOWN');
    expect(checks[1].textContent).toContain('PG_DEGRADED');
    expect(checks[2].textContent).toContain('CUSTOM_INFO');
    expect(el.textContent).toContain(L.keineOsds);
    expect(el.querySelector('table')).toBeNull();
  });

  it('hides the checks panel and falls back for empty health, host, and deviceClass', () => {
    const status = cephStatus({
      detail: {
        case: 'ceph',
        value: {
          fsid: 'fsid-2',
          health: '',
          checks: [],
          mons: 1,
          quorumNames: ['mon1'],
          osdsTotal: 1,
          osdsUp: 0,
          osdsIn: 1,
          pgsTotal: 0n,
          pgStates: [],
          bytesUsed: 512n,
          bytesAvail: 512n,
          bytesTotal: 1024n,
          osds: [{ id: 5, name: 'weird', host: '', up: false, in: true, crushWeight: 2, deviceClass: '', serverId: '' }],
        },
      },
    });
    const { el, text, osdRows } = setup(status);
    expect(el.querySelector('[data-testid="ceph-check"]')).toBeNull();
    expect(el.querySelector('[data-testid="ceph-health"]')).toBeNull();
    expect(text('ceph-summary')).toContain('–');
    const rows = osdRows();
    expect(rows).toHaveLength(1);
    expect(rows[0].cells[0].textContent?.trim()).toBe('osd.5');
    expect(rows[0].cells[1].textContent?.trim()).toBe('–');
    expect(rows[0].cells[2].textContent?.trim()).toBe('–');
    expect(rows[0].cells[3].textContent?.trim()).toBe('down · in');
  });

  it.each([
    ['readonly', Role.READONLY, false, false, false, false],
    ['operator', Role.OPERATOR, true, true, true, false],
    ['admin', Role.ADMIN, true, true, true, true],
  ])('enforces RBAC for %s on the OSD table', (_name, role, hasHeader, hasOut, hasIn, hasPurge) => {
    const { el, byLabel } = setup(cephStatus(), { role });
    expect(!!el.querySelector('th span.z-visually-hidden')).toBe(hasHeader);
    expect(!!byLabel(L.aktionOut('osd.0'))).toBe(hasOut);
    expect(!!byLabel(L.aktionIn('osd.2'))).toBe(hasIn);
    expect(!!byLabel(L.aktionPurge('osd.2'))).toBe(hasPurge);
    // In OSDs never offer In or Purge regardless of role.
    expect(byLabel(L.aktionIn('osd.0'))).toBeNull();
    expect(byLabel(L.aktionPurge('osd.0'))).toBeNull();
  });

  it.each([
    ['out', Role.OPERATOR, () => L.aktionOut('osd.0'), 0, 'osd.0', CephOsdOp.OUT, false],
    ['in', Role.OPERATOR, () => L.aktionIn('osd.2'), 2, 'osd.2', CephOsdOp.IN, true],
    ['purge', Role.ADMIN, () => L.aktionPurge('osd.2'), 2, 'osd.2', CephOsdOp.PURGE, true],
  ])('opens %s dialog, shows toast, and emits changed on success', async (_n, role, labelFn, osdId, osdName, op, isOut) => {
    const result: PluginActionResult = { message: `${osdName} done`, auditId: 'a-1' };
    const { byLabel, dialog, toast, changed, fixture } = setup(cephStatus(), { role, dialogResult: result });
    byLabel(labelFn())!.click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(OsdActionDialog, {
      data: { clusterId: 'c1', osdId, osdName, op, isOut },
    });
    expect(toast.success).toHaveBeenCalledWith(L.erfolg(result.message));
    expect(changed).toEqual([result]);
  });

  it('uses the default success toast when the result message is empty', async () => {
    const result: PluginActionResult = { message: '', auditId: 'a-2' };
    const { byLabel, toast, changed, fixture } = setup(cephStatus(), { dialogResult: result });
    byLabel(L.aktionOut('osd.0'))!.click();
    await settle(fixture);
    expect(toast.success).toHaveBeenCalledWith(L.erfolg(''));
    expect(changed).toEqual([result]);
  });

  it('stays quiet and does not emit changed when the dialog is dismissed', async () => {
    const { byLabel, toast, changed, fixture } = setup(cephStatus(), { dialogResult: undefined });
    byLabel(L.aktionOut('osd.0'))!.click();
    await settle(fixture);
    expect(toast.success).not.toHaveBeenCalled();
    expect(changed).toEqual([]);
  });
});
