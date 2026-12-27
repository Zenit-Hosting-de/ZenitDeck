import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { JobState } from '../../../gen/zenitdeck/api/v1/updates_pb';
import {
  CephOsdOp,
  ClusterPluginService,
  PluginHealthState,
  type PluginStatus,
} from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { buttonByText, settle } from '../clusters/spec-helpers';
import { ClusterPluginStatus } from './cluster-plugin-status';
import {
  CLUSTER_PLUGINS_SETTINGS,
  DEFAULT_CLUSTER_PLUGINS_SETTINGS,
} from './cluster-plugins-settings';
import { MemberPlanDialog } from './member-plan-dialog';
import { OsdActionDialog } from './osd-action-dialog';
import { PatroniSwitchoverDialog } from './patroni-switchover-dialog';
import { RedisFailoverDialog } from './redis-failover-dialog';
import { cephStatus, keepalivedStatus, patroniStatus, pveStatus, redisStatus } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.clusterPlugins;

interface Options {
  role?: Role;
  status?: PluginStatus;
  fail?: ConnectError;
  /** What the opened dialog closes with. */
  dialogResult?: unknown;
  refreshMs?: number;
}

async function setup(options: Options = {}) {
  let loads = 0;
  const transport = createRouterTransport((router) =>
    router.service(ClusterPluginService, {
      getPluginStatus: (req) => {
        loads++;
        if (options.fail) {
          throw options.fail;
        }
        expect(req.clusterId).toBe('c1');
        return { status: options.status ?? pveStatus() };
      },
    }),
  );
  const dialog = { open: vi.fn(() => ({ closed: of(options.dialogResult) })) };
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      {
        provide: CLUSTER_PLUGINS_SETTINGS,
        useValue: { ...DEFAULT_CLUSTER_PLUGINS_SETTINGS, refreshMs: options.refreshMs ?? 0 },
      },
    ],
  });
  TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role: options.role ?? Role.OPERATOR }));
  const fixture = TestBed.createComponent(ClusterPluginStatus);
  fixture.componentRef.setInput('clusterId', 'c1');
  await settle(fixture, 6);
  const el = fixture.nativeElement as HTMLElement;
  const all = (testId: string) => [...el.querySelectorAll<HTMLElement>(`[data-testid="${testId}"]`)];
  const text = (testId: string) => el.querySelector(`[data-testid="${testId}"]`)?.textContent?.replace(/\s+/g, ' ').trim() ?? '';
  const byLabel = (label: string) => el.querySelector<HTMLButtonElement>(`button[aria-label="${label}"]`);
  return { fixture, el, dialog, toast, all, text, byLabel, loads: () => loads };
}

describe('ClusterPluginStatus', () => {
  it('shows a load error with retry', async () => {
    const { text } = await setup({ fail: new ConnectError('not a plugin type', Code.FailedPrecondition) });
    expect(text('plugin-error')).toContain(T.ladeFehler);
  });

  it('shows state, reasons, observed time and member health', async () => {
    const status = pveStatus({
      state: PluginHealthState.DEGRADED,
      reasons: ['node pve3 is offline'],
      members: [
        { serverId: 'srv-1', serverName: 'node-01', healthy: true },
        { serverId: 'srv-3', serverName: 'node-03', healthy: false, reasons: ['offline'] },
      ],
    });
    const { text, all } = await setup({ status });
    expect(text('plugin-state')).toBe(T.zustand.beeintraechtigt);
    expect(text('plugin-reasons')).toContain('node pve3 is offline');
    expect(text('plugin-observed')).toContain('Stand');
    const members = all('plugin-member');
    expect(members[0].textContent).toContain('node-03');
    expect(members[0].textContent).toContain(T.mitglieder.problem);
  });

  it('renders the Proxmox nodes and quorum', async () => {
    const { all, text } = await setup({ status: pveStatus() });
    expect(text('pve-quorum')).toBe(T.pve.quorate);
    expect(text('pve-summary')).toContain('2 von 3');
    const nodes = all('pve-node');
    expect(nodes).toHaveLength(3);
    expect(nodes[0].textContent).toContain('pve3');
    expect(nodes[0].textContent).toContain(T.pve.offline);
    expect(nodes[1].querySelector('a')?.getAttribute('href')).toBe('/servers/srv-1');
  });

  describe('Ceph', () => {
    it('shows health, checks and the OSD table', async () => {
      const { all, text } = await setup({ status: cephStatus() });
      expect(text('ceph-summary')).toContain('HEALTH_WARN');
      expect(text('ceph-summary')).toContain('3 von 3 im Quorum');
      expect(all('ceph-check')[0].textContent).toContain('OSD_DOWN');
      const osds = all('ceph-osd');
      expect(osds.map((r) => r.querySelector('td')?.textContent?.trim())).toEqual(['osd.2', 'osd.0', 'osd.1']);
    });

    it.each([
      ['readonly', Role.READONLY, false, false, false],
      ['operator', Role.OPERATOR, true, true, false],
      ['admin', Role.ADMIN, true, true, true],
    ])('%s sees the allowed OSD actions', async (_n, role, out, inn, purge) => {
      const { byLabel } = await setup({ status: cephStatus(), role });
      expect(!!byLabel(T.ceph.aktionOut('osd.0'))).toBe(out);
      expect(!!byLabel(T.ceph.aktionIn('osd.2'))).toBe(inn);
      expect(!!byLabel(T.ceph.aktionPurge('osd.2'))).toBe(purge);
      // Never on an OSD that is in.
      expect(byLabel(T.ceph.aktionPurge('osd.0'))).toBeNull();
      expect(byLabel(T.ceph.aktionIn('osd.0'))).toBeNull();
    });

    it('opens the purge dialog and reloads after success', async () => {
      const { byLabel, dialog, toast, fixture, loads } = await setup({
        status: cephStatus(),
        role: Role.ADMIN,
        dialogResult: { message: 'osd.2 purged', auditId: 'a1' },
      });
      const before = loads();
      byLabel(T.ceph.aktionPurge('osd.2'))!.click();
      await settle(fixture, 6);
      expect(dialog.open).toHaveBeenCalledWith(OsdActionDialog, {
        data: { clusterId: 'c1', osdId: 2, osdName: 'osd.2', op: CephOsdOp.PURGE, isOut: true },
      });
      expect(toast.success).toHaveBeenCalledWith('osd.2 purged');
      expect(loads()).toBe(before + 1);
    });

    it('does not reload when the dialog is dismissed', async () => {
      const { byLabel, fixture, loads, toast } = await setup({ status: cephStatus() });
      const before = loads();
      byLabel(T.ceph.aktionOut('osd.0'))!.click();
      await settle(fixture, 6);
      expect(toast.success).not.toHaveBeenCalled();
      expect(loads()).toBe(before);
    });
  });

  it('renders the keepalived VIPs per member', async () => {
    const { all } = await setup({ status: keepalivedStatus() });
    const vips = all('keepalived-vip');
    expect(vips[0].textContent).toContain('lb-01');
    expect(vips[1].textContent).toContain(T.keepalived.keinHalter);
    const members = all('keepalived-member');
    expect(members[0].textContent).toContain('lb-01');
    expect(members[0].textContent).toContain('10.0.0.100/24');
  });

  describe('Patroni', () => {
    it('shows the leader first and opens the switchover dialog', async () => {
      const { all, el, dialog, fixture } = await setup({ status: patroniStatus() });
      const rows = all('patroni-member');
      expect(rows[0].textContent).toContain('pg2');
      buttonByText(el, T.patroni.switchover).click();
      await settle(fixture);
      expect(dialog.open).toHaveBeenCalledWith(PatroniSwitchoverDialog, {
        data: { clusterId: 'c1', clusterName: 'prod-ha-patroni', candidates: ['pg1'], hasLeader: true },
      });
    });

    it('offers a failover without leader and nothing to readonly', async () => {
      const noLeader = patroniStatus();
      if (noLeader.detail.case === 'patroni') {
        noLeader.detail.value.leader = '';
      }
      const op = await setup({ status: noLeader });
      expect(() => buttonByText(op.el, T.patroni.failover)).not.toThrow();
      TestBed.resetTestingModule();
      const ro = await setup({ status: patroniStatus(), role: Role.READONLY });
      expect(() => buttonByText(ro.el, T.patroni.switchover)).toThrow();
    });
  });

  describe('Redis Sentinel', () => {
    it('shows masters and sentinels and opens the failover dialog', async () => {
      const { all, byLabel, dialog, fixture } = await setup({ status: redisStatus() });
      expect(all('redis-master')[0].textContent).toContain('10.0.0.21:6379');
      expect(all('redis-sentinel')[2].textContent).toContain('agent not connected');
      byLabel(T.redis.aktionFailover('mymaster'))!.click();
      await settle(fixture);
      expect(dialog.open).toHaveBeenCalledWith(RedisFailoverDialog, {
        data: { clusterId: 'c1', clusterName: 'prod-ha-redis-sentinel', masterName: 'mymaster' },
      });
    });

    it('hides the failover from readonly users', async () => {
      const { byLabel } = await setup({ status: redisStatus(), role: Role.READONLY });
      expect(byLabel(T.redis.aktionFailover('mymaster'))).toBeNull();
    });
  });

  describe('membership plans', () => {
    const members = [
      { serverId: 'srv-1', serverName: 'node-01' },
      { serverId: 'srv-2', serverName: 'node-02' },
      { serverId: 'srv-3', serverName: 'node-03' },
    ];

    it.each([
      ['join', 'plan-join', false, Role.OPERATOR],
      ['remove', 'plan-remove', true, Role.ADMIN],
    ])('%s opens the plan dialog', async (operation, testId, isAdmin, role) => {
      const { el, dialog, fixture } = await setup({ role });
      el.querySelector<HTMLButtonElement>(`[data-testid="${testId}"]`)!.click();
      await settle(fixture);
      expect(dialog.open).toHaveBeenCalledWith(MemberPlanDialog, {
        data: { clusterId: 'c1', clusterName: 'prod-proxmox', operation, members, isAdmin },
      });
    });

    it('reloads and reports a finished job', async () => {
      const { el, fixture, toast, loads } = await setup({ dialogResult: { jobId: 'j1', state: JobState.SUCCEEDED } });
      const before = loads();
      el.querySelector<HTMLButtonElement>('[data-testid="plan-join"]')!.click();
      await settle(fixture, 6);
      expect(toast.success).toHaveBeenCalledWith(T.plan.erfolg);
      expect(loads()).toBe(before + 1);
    });

    it('says when the job still runs and stays quiet when dismissed', async () => {
      const running = await setup({ dialogResult: { jobId: 'j1', state: undefined } });
      running.el.querySelector<HTMLButtonElement>('[data-testid="plan-join"]')!.click();
      await settle(running.fixture, 6);
      expect(running.toast.info).toHaveBeenCalledWith(T.plan.laeuftWeiter);
      TestBed.resetTestingModule();
      const dismissed = await setup();
      const before = dismissed.loads();
      dismissed.el.querySelector<HTMLButtonElement>('[data-testid="plan-remove"]')!.click();
      await settle(dismissed.fixture, 6);
      expect(dismissed.toast.info).not.toHaveBeenCalled();
      expect(dismissed.loads()).toBe(before);
    });

    it('hides the plan actions from readonly users', async () => {
      const { el } = await setup({ role: Role.READONLY });
      expect(el.querySelector('[data-testid="plan-join"]')).toBeNull();
      expect(el.querySelector('[data-testid="plan-remove"]')).toBeNull();
    });
  });

  it('pauses polling while hidden, refreshes on visible, and stops on destroy', async () => {
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    let state: DocumentVisibilityState = 'visible';
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => state });
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    try {
      const { fixture, loads } = await setup({ refreshMs: 5000 });
      expect(loads()).toBe(1);

      vi.advanceTimersByTime(5000);
      await settle(fixture);
      expect(loads()).toBe(2);

      state = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      vi.advanceTimersByTime(10_000);
      await settle(fixture);
      expect(loads()).toBe(2);

      state = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      await settle(fixture);
      expect(loads()).toBe(3);

      fixture.destroy();
      vi.advanceTimersByTime(10_000);
      state = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      state = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      expect(loads()).toBe(3);
    } finally {
      vi.useRealTimers();
      if (descriptor) {
        Object.defineProperty(document, 'visibilityState', descriptor);
      } else {
        delete (document as { visibilityState?: DocumentVisibilityState }).visibilityState;
      }
    }
  });

  it('shows a loading skeleton while the initial status request is pending', async () => {
    let resolveReq!: (value: { status: PluginStatus }) => void;
    const transport = createRouterTransport((router) =>
      router.service(ClusterPluginService, {
        getPluginStatus: () =>
          new Promise<{ status: PluginStatus }>((resolve) => {
            resolveReq = resolve;
          }),
      }),
    );
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: ZDialog, useValue: { open: vi.fn() } },
        { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() } },
        {
          provide: CLUSTER_PLUGINS_SETTINGS,
          useValue: { ...DEFAULT_CLUSTER_PLUGINS_SETTINGS, refreshMs: 0 },
        },
      ],
    });
    TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role: Role.READONLY }));
    const fixture = TestBed.createComponent(ClusterPluginStatus);
    fixture.componentRef.setInput('clusterId', 'c1');
    fixture.detectChanges();
    await new Promise((r) => setTimeout(r, 0));
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector(`[aria-label="${T.laedt}"]`)).not.toBeNull();
    expect(el.querySelector('[data-testid="plugin-error"]')).toBeNull();
    expect(el.querySelector('[data-testid="plugin-state"]')).toBeNull();

    resolveReq({ status: pveStatus() });
    await settle(fixture, 6);
    expect(el.querySelector('[data-testid="plugin-state"]')?.textContent?.trim()).toBe(T.zustand.gesund);
  });

  it('retries after a load error and renders the recovered status', async () => {
    let calls = 0;
    const transport = createRouterTransport((router) =>
      router.service(ClusterPluginService, {
        getPluginStatus: () => {
          calls++;
          if (calls === 1) {
            throw new ConnectError('temporary failure', Code.Unavailable);
          }
          return { status: pveStatus() };
        },
      }),
    );
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: ZDialog, useValue: { open: vi.fn() } },
        { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() } },
        {
          provide: CLUSTER_PLUGINS_SETTINGS,
          useValue: { ...DEFAULT_CLUSTER_PLUGINS_SETTINGS, refreshMs: 0 },
        },
      ],
    });
    TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role: Role.OPERATOR }));
    const fixture = TestBed.createComponent(ClusterPluginStatus);
    fixture.componentRef.setInput('clusterId', 'c1');
    await settle(fixture, 6);

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('[data-testid="plugin-error"]')?.textContent).toContain(T.ladeFehler);
    buttonByText(el, T.erneutLaden).click();
    await settle(fixture, 6);
    expect(calls).toBe(2);
    expect(el.querySelector('[data-testid="plugin-error"]')).toBeNull();
    expect(el.querySelector('[data-testid="plugin-state"]')?.textContent?.trim()).toBe(T.zustand.gesund);
  });

  it('shows a danger reasons alert for CRITICAL state and hides optional sections when absent', async () => {
    const critical = pveStatus({
      state: PluginHealthState.CRITICAL,
      reasons: ['quorum lost'],
      observedAt: undefined,
      members: [],
    });
    const { el } = await setup({ status: critical });
    expect(el.querySelector('[data-testid="plugin-state"]')?.textContent?.trim()).toBe(T.zustand.kritisch);
    expect(el.querySelector('[data-testid="plugin-reasons"]')?.classList.contains('z-alert--danger')).toBe(true);
    expect(el.querySelector('[data-testid="plugin-observed"]')).toBeNull();
    expect(el.querySelectorAll('[data-testid="plugin-member"]')).toHaveLength(0);
    expect(el.querySelector<HTMLButtonElement>('[data-testid="plan-join"]')?.disabled).toBe(false);
    expect(el.querySelector<HTMLButtonElement>('[data-testid="plan-remove"]')?.disabled).toBe(true);
  });

  it('hides the reasons alert when empty and falls back for unnamed members without reasons', async () => {
    const status = pveStatus({
      reasons: [],
      members: [{ serverId: 'srv-9', serverName: '', healthy: true, reasons: [] }],
    });
    const { el, all } = await setup({ status });
    expect(el.querySelector('[data-testid="plugin-reasons"]')).toBeNull();
    const row = all('plugin-member')[0];
    expect(row.querySelector('a')?.getAttribute('href')).toBe('/servers/srv-9');
    expect(row.querySelector('a')?.textContent?.trim()).toBe('srv-9');
    expect(row.querySelectorAll('td')[2].textContent?.trim()).toBe('–');
  });

  it('handles unknown detail case gracefully without crashing', async () => {
    const status = pveStatus({ detail: { case: undefined } });
    const { text } = await setup({ status });
    expect(text('plugin-state')).toBe(T.zustand.gesund);
  });

  it('reloads when the refresh button is clicked or clusterId changes', async () => {
    const seenIds: string[] = [];
    const transport = createRouterTransport((router) =>
      router.service(ClusterPluginService, {
        getPluginStatus: (req) => {
          seenIds.push(req.clusterId);
          return { status: pveStatus({ clusterId: req.clusterId }) };
        },
      }),
    );
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: ZDialog, useValue: { open: vi.fn() } },
        { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() } },
        {
          provide: CLUSTER_PLUGINS_SETTINGS,
          useValue: { ...DEFAULT_CLUSTER_PLUGINS_SETTINGS, refreshMs: 0 },
        },
      ],
    });
    TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role: Role.OPERATOR }));
    const fixture = TestBed.createComponent(ClusterPluginStatus);
    fixture.componentRef.setInput('clusterId', 'c1');
    await settle(fixture, 6);
    expect(seenIds).toEqual(['c1']);

    buttonByText(fixture.nativeElement as HTMLElement, T.aktualisieren).click();
    await settle(fixture, 6);
    expect(seenIds).toEqual(['c1', 'c1']);

    fixture.componentRef.setInput('clusterId', 'c2');
    await settle(fixture, 6);
    expect(seenIds).toEqual(['c1', 'c1', 'c2']);
  });

  it('skips polling reload while a previous status request is still in flight', async () => {
    let calls = 0;
    let resolveFirst!: (value: { status: PluginStatus }) => void;
    const transport = createRouterTransport((router) =>
      router.service(ClusterPluginService, {
        getPluginStatus: () => {
          calls++;
          if (calls === 1) {
            return new Promise<{ status: PluginStatus }>((resolve) => {
              resolveFirst = resolve;
            });
          }
          return { status: pveStatus() };
        },
      }),
    );
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    try {
      TestBed.configureTestingModule({
        providers: [
          provideRouter([]),
          { provide: CONNECT_TRANSPORT, useValue: transport },
          { provide: ZDialog, useValue: { open: vi.fn() } },
          { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() } },
          {
            provide: CLUSTER_PLUGINS_SETTINGS,
            useValue: { ...DEFAULT_CLUSTER_PLUGINS_SETTINGS, refreshMs: 5000 },
          },
        ],
      });
      TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role: Role.READONLY }));
      const fixture = TestBed.createComponent(ClusterPluginStatus);
      fixture.componentRef.setInput('clusterId', 'c1');
      fixture.detectChanges();
      await new Promise((r) => setTimeout(r, 0));
      expect(calls).toBe(1);

      vi.advanceTimersByTime(15_000);
      await new Promise((r) => setTimeout(r, 0));
      expect(calls).toBe(1);

      resolveFirst({ status: pveStatus() });
      await settle(fixture, 6);
      vi.advanceTimersByTime(5000);
      await settle(fixture, 6);
      expect(calls).toBe(2);
    } finally {
      vi.useRealTimers();
    }
  });

  it('falls back to input clusterId when status.clusterId is empty and reloads silently on FAILED job', async () => {
    const status = pveStatus({ clusterId: '' });
    const { el, dialog, toast, fixture, loads } = await setup({
      status,
      role: Role.ADMIN,
      dialogResult: { jobId: 'j-fail', state: JobState.FAILED },
    });
    const before = loads();
    el.querySelector<HTMLButtonElement>('[data-testid="plan-join"]')!.click();
    await settle(fixture, 6);
    expect(dialog.open).toHaveBeenCalledWith(
      MemberPlanDialog,
      expect.objectContaining({ data: expect.objectContaining({ clusterId: 'c1', isAdmin: true }) }),
    );
    expect(toast.success).not.toHaveBeenCalled();
    expect(toast.info).not.toHaveBeenCalled();
    expect(loads()).toBe(before + 1);
  });

  it('reloads when a child view emits changed', async () => {
    const { byLabel, fixture, loads, toast } = await setup({
      status: cephStatus(),
      role: Role.OPERATOR,
      dialogResult: { message: 'osd.0 out', auditId: 'a1' },
    });
    const before = loads();
    byLabel(T.ceph.aktionOut('osd.0'))!.click();
    await settle(fixture, 6);
    expect(toast.success).toHaveBeenCalledWith('osd.0 out');
    expect(loads()).toBe(before + 1);
  });
});
