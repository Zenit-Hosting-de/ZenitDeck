import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import type { PluginStatus } from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { SessionStore } from '../../core/auth/session-store';
import { buttonByText, settle } from '../clusters/spec-helpers';
import type { PluginActionResult } from './cluster-plugins-api';
import { CLUSTER_PLUGINS_SETTINGS, DEFAULT_CLUSTER_PLUGINS_SETTINGS } from './cluster-plugins-settings';
import { PatroniPluginStatus } from './patroni-status';
import { PatroniSwitchoverDialog } from './patroni-switchover-dialog';
import { patroniStatus, pveStatus } from './testing';
import { TEXTE } from '../../i18n/texte';

const L = TEXTE.clusterPlugins.patroni;

interface Options {
  role?: Role;
  dialogResult?: PluginActionResult;
  lagWarnBytes?: number;
}

function setup(status: PluginStatus, options: Options = {}) {
  const dialog = { open: vi.fn(() => ({ closed: of(options.dialogResult) })) };
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      {
        provide: CLUSTER_PLUGINS_SETTINGS,
        useValue: {
          ...DEFAULT_CLUSTER_PLUGINS_SETTINGS,
          patroniLagWarnBytes: options.lagWarnBytes ?? DEFAULT_CLUSTER_PLUGINS_SETTINGS.patroniLagWarnBytes,
        },
      },
    ],
  });
  TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role: options.role ?? Role.OPERATOR }));
  const fixture = TestBed.createComponent(PatroniPluginStatus);
  const changed: PluginActionResult[] = [];
  fixture.componentInstance.changed.subscribe((res) => changed.push(res));
  fixture.componentRef.setInput('status', status);
  fixture.detectChanges();
  const el = fixture.nativeElement as HTMLElement;
  const text = (testId: string) =>
    el.querySelector(`[data-testid="${testId}"]`)?.textContent?.replace(/\s+/g, ' ').trim() ?? '';
  const rows = () => [...el.querySelectorAll<HTMLTableRowElement>('[data-testid="patroni-member"]')];
  return { fixture, el, dialog, toast, changed, text, rows };
}

describe('PatroniPluginStatus', () => {
  it('renders nothing when detail is not patroni', () => {
    const { el } = setup(pveStatus());
    expect(el.querySelector('[data-testid="patroni-summary"]')).toBeNull();
    expect(el.querySelector('[data-testid="patroni-member"]')).toBeNull();
  });

  it('shows paused alert, fallback summary values, and empty state when there are no members', () => {
    const status = patroniStatus({
      detail: {
        case: 'patroni',
        value: {
          scope: '',
          leader: '',
          paused: true,
          sourceServerId: '',
          members: [],
        },
      },
    });
    const { el, text, rows } = setup(status, { role: Role.ADMIN });
    expect(text('patroni-paused')).toContain(L.pausiert);
    expect(text('patroni-summary')).toContain('–');
    expect(text('patroni-summary')).toContain(L.keinLeader);
    expect(rows()).toHaveLength(0);
    expect(el.textContent).toContain(L.keineMitglieder);
    expect(el.querySelector('table')).toBeNull();
    expect(el.querySelector('button')).toBeNull();
  });

  it('hides the switchover button when only one member exists or user is readonly', () => {
    const single = patroniStatus({
      detail: {
        case: 'patroni',
        value: {
          scope: 'pg-main',
          leader: 'pg1',
          paused: false,
          sourceServerId: 'srv-1',
          members: [
            { name: 'pg1', role: 'leader', state: 'running', host: '10.0.0.11', port: 5432, timeline: 1n, serverId: 'srv-1' },
          ],
        },
      },
    });
    const op = setup(single, { role: Role.ADMIN });
    expect(op.el.querySelector('button')).toBeNull();
    expect(op.el.querySelector('[data-testid="patroni-paused"]')).toBeNull();

    TestBed.resetTestingModule();
    const ro = setup(patroniStatus(), { role: Role.READONLY });
    expect(ro.el.querySelector('button')).toBeNull();
  });

  it('sorts leader first, formats lag/host/state/server fallbacks, and warns on high replica lag', () => {
    const status = patroniStatus({
      members: [{ serverId: 'srv-1', serverName: 'db-01', healthy: true }],
      detail: {
        case: 'patroni',
        value: {
          scope: 'pg-main',
          leader: 'pg2',
          paused: false,
          sourceServerId: 'srv-1',
          members: [
            {
              name: 'pg1',
              role: 'replica',
              state: 'streaming',
              host: '10.0.0.11',
              port: 5432,
              timeline: 4n,
              lagBytes: 2048n,
              serverId: 'srv-1',
            },
            {
              name: 'pg2',
              role: 'leader',
              state: 'running',
              host: 'fd00::1',
              port: 5432,
              timeline: 4n,
              lagBytes: 99999n,
              serverId: 'srv-unlisted',
            },
            {
              name: 'pg3',
              role: 'replica',
              state: '',
              host: '',
              port: 0,
              timeline: 3n,
              lagBytes: 0n,
              serverId: '',
            },
          ],
        },
      },
    });
    const { rows } = setup(status, { lagWarnBytes: 1024 });
    const memberRows = rows();
    expect(memberRows.map((r) => r.cells[0].textContent?.trim())).toEqual(['pg2', 'pg1', 'pg3']);

    // Leader always shows dash for lag, brackets IPv6 host, and resolves unlisted serverId as fallback link text.
    expect(memberRows[0].cells[3].textContent?.trim()).toBe('[fd00::1]:5432');
    expect(memberRows[0].cells[5].textContent?.trim()).toBe('–');
    expect(memberRows[0].cells[6].querySelector('a')?.getAttribute('href')).toBe('/servers/srv-unlisted');
    expect(memberRows[0].cells[6].textContent?.trim()).toBe('srv-unlisted');

    // Replica above lagWarnBytes shows formatted bytes and warning badge class.
    expect(memberRows[1].cells[2].querySelector('z-badge')?.classList.contains('z-badge--warning')).toBe(true);
    expect(memberRows[1].cells[3].textContent?.trim()).toBe('10.0.0.11:5432');
    expect(memberRows[1].cells[5].textContent?.trim()).toBe('2\u00a0KiB');
    expect(memberRows[1].cells[6].textContent?.trim()).toBe('db-01');

    // Member with empty state, host, and serverId renders dashes and danger badge.
    expect(memberRows[2].cells[2].textContent?.trim()).toBe('–');
    expect(memberRows[2].cells[2].querySelector('z-badge')?.classList.contains('z-badge--danger')).toBe(true);
    expect(memberRows[2].cells[3].textContent?.trim()).toBe('–');
    expect(memberRows[2].cells[6].querySelector('a')).toBeNull();
    expect(memberRows[2].cells[6].textContent?.trim()).toBe('–');
  });

  it('opens switchover dialog for operator/admin, shows toast, and emits changed', async () => {
    const result: PluginActionResult = { message: 'leader moved', auditId: 'a-1' };
    const { el, dialog, toast, changed, fixture } = setup(patroniStatus(), {
      role: Role.ADMIN,
      dialogResult: result,
    });
    buttonByText(el, L.switchover).click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(PatroniSwitchoverDialog, {
      data: {
        clusterId: 'c1',
        clusterName: 'prod-ha-patroni',
        candidates: ['pg1'],
        hasLeader: true,
      },
    });
    expect(toast.success).toHaveBeenCalledWith(L.erfolg('leader moved'));
    expect(changed).toEqual([result]);
  });

  it('opens failover dialog without leader, uses fallback toast for empty message, and stays quiet on cancel', async () => {
    const noLeader = patroniStatus();
    if (noLeader.detail.case === 'patroni') {
      noLeader.detail.value.leader = '';
    }
    const emptyMsg: PluginActionResult = { message: '', auditId: 'a-2' };
    const ok = setup(noLeader, { role: Role.OPERATOR, dialogResult: emptyMsg });
    buttonByText(ok.el, L.failover).click();
    await settle(ok.fixture);
    expect(ok.dialog.open).toHaveBeenCalledWith(PatroniSwitchoverDialog, {
      data: {
        clusterId: 'c1',
        clusterName: 'prod-ha-patroni',
        candidates: ['pg1', 'pg2'],
        hasLeader: false,
      },
    });
    expect(ok.toast.success).toHaveBeenCalledWith(L.erfolg(''));
    expect(ok.changed).toEqual([emptyMsg]);

    TestBed.resetTestingModule();
    const dismissed = setup(noLeader, { role: Role.OPERATOR, dialogResult: undefined });
    buttonByText(dismissed.el, L.failover).click();
    await settle(dismissed.fixture);
    expect(dismissed.toast.success).not.toHaveBeenCalled();
    expect(dismissed.changed).toEqual([]);
  });
});
