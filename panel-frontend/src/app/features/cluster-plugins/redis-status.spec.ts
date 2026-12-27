import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import type { PluginStatus } from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { SessionStore } from '../../core/auth/session-store';
import { settle } from '../clusters/spec-helpers';
import type { PluginActionResult } from './cluster-plugins-api';
import { RedisFailoverDialog } from './redis-failover-dialog';
import { RedisPluginStatus } from './redis-status';
import { pveStatus, redisStatus } from './testing';
import { TEXTE } from '../../i18n/texte';

const L = TEXTE.clusterPlugins.redis;

interface Options {
  role?: Role;
  dialogResult?: PluginActionResult;
}

function setup(status: PluginStatus, options: Options = {}) {
  const dialog = { open: vi.fn(() => ({ closed: of(options.dialogResult) })) };
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
    ],
  });
  TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role: options.role ?? Role.OPERATOR }));
  const fixture = TestBed.createComponent(RedisPluginStatus);
  const changed: PluginActionResult[] = [];
  fixture.componentInstance.changed.subscribe((res) => changed.push(res));
  fixture.componentRef.setInput('status', status);
  fixture.detectChanges();
  const el = fixture.nativeElement as HTMLElement;
  const masters = () => [...el.querySelectorAll<HTMLTableRowElement>('[data-testid="redis-master"]')];
  const sentinels = () => [...el.querySelectorAll<HTMLTableRowElement>('[data-testid="redis-sentinel"]')];
  const byLabel = (label: string) => el.querySelector<HTMLButtonElement>(`button[aria-label="${label}"]`);
  return { fixture, el, dialog, toast, changed, masters, sentinels, byLabel };
}

describe('RedisPluginStatus', () => {
  it('renders nothing when detail is not redis', () => {
    const { el } = setup(pveStatus());
    expect(el.querySelector('[data-testid="redis-master"]')).toBeNull();
    expect(el.querySelector('[data-testid="redis-sentinel"]')).toBeNull();
  });

  it('shows empty state when no masters are monitored', () => {
    const status = redisStatus({
      detail: {
        case: 'redis',
        value: { sourceServerId: 'srv-1', masters: [], sentinels: [] },
      },
    });
    const { el, masters, sentinels } = setup(status);
    expect(masters()).toHaveLength(0);
    expect(sentinels()).toHaveLength(0);
    expect(el.textContent).toContain(L.keineMaster);
  });

  it('renders master health badges, IPv6 hostPort, quorum messages, flags, and sentinel fallbacks', () => {
    const status = redisStatus({
      detail: {
        case: 'redis',
        value: {
          sourceServerId: 'srv-1',
          masters: [
            {
              name: 'cache-a',
              ip: 'fd00::10',
              port: 6379,
              flags: ['master', 's_down'],
              numReplicas: 1,
              numOtherSentinels: 2,
              quorum: 2,
              quorumOk: false,
              quorumMessage: 'only 1 sentinel agrees',
              ok: true,
              seenBySentinels: 2,
            },
            {
              name: 'cache-b',
              ip: '',
              port: 0,
              flags: [],
              numReplicas: 0,
              numOtherSentinels: 0,
              quorum: 2,
              quorumOk: false,
              quorumMessage: '',
              ok: false,
              seenBySentinels: 1,
            },
          ],
          sentinels: [
            { serverId: 'srv-1', serverName: '', reachable: true, masters: 2, error: '' },
            { serverId: 'srv-2', serverName: 'node-02', reachable: false, masters: 0, error: 'timeout' },
          ],
        },
      },
    });
    const { masters, sentinels } = setup(status);
    const mRows = masters();
    expect(mRows).toHaveLength(2);
    expect(mRows[0].cells[1].textContent?.trim()).toBe('[fd00::10]:6379');
    expect(mRows[0].cells[3].textContent?.trim()).toBe('3');
    expect(mRows[0].cells[4].textContent).toContain(L.quorumWert(2));
    expect(mRows[0].cells[4].textContent).toContain('only 1 sentinel agrees');
    expect(mRows[0].cells[5].textContent?.trim()).toBe('master,s_down');

    expect(mRows[1].cells[1].textContent?.trim()).toBe('–');
    expect(mRows[1].cells[3].textContent?.trim()).toBe('1');
    expect(mRows[1].cells[4].textContent).toContain(L.quorumFehlt);
    expect(mRows[1].cells[5].textContent?.trim()).toBe('–');

    const sRows = sentinels();
    expect(sRows).toHaveLength(2);
    expect(sRows[0].cells[0].querySelector('a')?.getAttribute('href')).toBe('/servers/srv-1');
    expect(sRows[0].cells[0].textContent?.trim()).toBe('srv-1');
    expect(sRows[0].cells[1].textContent?.trim()).toBe(L.erreichbar);
    expect(sRows[0].cells[3].textContent?.trim()).toBe('–');

    expect(sRows[1].cells[0].textContent?.trim()).toBe('node-02');
    expect(sRows[1].cells[1].textContent?.trim()).toBe(L.nichtErreichbar);
    expect(sRows[1].cells[3].textContent?.trim()).toBe('timeout');
  });

  it('enforces RBAC and hides failover for invalid master names', () => {
    const status = redisStatus({
      detail: {
        case: 'redis',
        value: {
          sourceServerId: 'srv-1',
          masters: [
            {
              name: 'valid-master',
              ip: '10.0.0.1',
              port: 6379,
              flags: ['master'],
              numReplicas: 1,
              numOtherSentinels: 2,
              quorum: 2,
              quorumOk: true,
              ok: true,
              seenBySentinels: 3,
            },
            {
              name: 'bad name!',
              ip: '10.0.0.2',
              port: 6379,
              flags: ['master'],
              numReplicas: 1,
              numOtherSentinels: 2,
              quorum: 2,
              quorumOk: true,
              ok: true,
              seenBySentinels: 3,
            },
          ],
          sentinels: [],
        },
      },
    });

    const ro = setup(status, { role: Role.READONLY });
    expect(ro.el.querySelector('th span.z-visually-hidden')).toBeNull();
    expect(ro.byLabel(L.aktionFailover('valid-master'))).toBeNull();

    TestBed.resetTestingModule();
    const op = setup(status, { role: Role.OPERATOR });
    expect(op.el.querySelector('th span.z-visually-hidden')).not.toBeNull();
    expect(op.byLabel(L.aktionFailover('valid-master'))).not.toBeNull();
    expect(op.byLabel(L.aktionFailover('bad name!'))).toBeNull();

    TestBed.resetTestingModule();
    const admin = setup(status, { role: Role.ADMIN });
    expect(admin.byLabel(L.aktionFailover('valid-master'))).not.toBeNull();
    expect(admin.byLabel(L.aktionFailover('bad name!'))).toBeNull();
  });

  it('opens failover dialog, shows toast (including empty-message fallback), and emits changed', async () => {
    const res: PluginActionResult = { message: 'switched', auditId: 'a-1' };
    const ok = setup(redisStatus(), { role: Role.ADMIN, dialogResult: res });
    ok.byLabel(L.aktionFailover('mymaster'))!.click();
    await settle(ok.fixture);
    expect(ok.dialog.open).toHaveBeenCalledWith(RedisFailoverDialog, {
      data: { clusterId: 'c1', clusterName: 'prod-ha-redis-sentinel', masterName: 'mymaster' },
    });
    expect(ok.toast.success).toHaveBeenCalledWith(L.erfolg('switched'));
    expect(ok.changed).toEqual([res]);

    TestBed.resetTestingModule();
    const emptyRes: PluginActionResult = { message: '', auditId: 'a-2' };
    const fallback = setup(redisStatus(), { dialogResult: emptyRes });
    fallback.byLabel(L.aktionFailover('mymaster'))!.click();
    await settle(fallback.fixture);
    expect(fallback.toast.success).toHaveBeenCalledWith(L.erfolg(''));
    expect(fallback.changed).toEqual([emptyRes]);

    TestBed.resetTestingModule();
    const dismissed = setup(redisStatus(), { dialogResult: undefined });
    dismissed.byLabel(L.aktionFailover('mymaster'))!.click();
    await settle(dismissed.fixture);
    expect(dismissed.toast.success).not.toHaveBeenCalled();
    expect(dismissed.changed).toEqual([]);
  });
});
