import { TestBed } from '@angular/core/testing';
import { Router, provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of, Subject } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  LogicalClusterService,
  RolloutService,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { ServerStatus } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { StepUpDialog } from '../../shared/step-up/step-up-dialog';
import { DEFAULT_ROLLOUTS_SETTINGS, ROLLOUTS_SETTINGS } from '../rollouts/rollouts-settings';
import { StartRolloutDialog } from '../rollouts/start-rollout-dialog';
import { ClusterDetail } from './cluster-detail';
import { CLUSTERS_SETTINGS, DEFAULT_CLUSTERS_SETTINGS } from './clusters-settings';
import { label, settle } from './spec-helpers';
import { testCluster, testDrift, testHealth, testItem, testMember } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.cluster;

interface DetailSetupOpts {
  role?: Role;
  type?: string;
  detailRefreshMs?: number;
  emptyMembers?: boolean;
  emptyItems?: boolean;
  failCluster?: boolean;
  failConfig?: boolean;
  deleteCluster?: (call: number) => void;
  stepUpResult?: boolean | undefined;
}

async function setup(roleOrOpts: Role | DetailSetupOpts = Role.OPERATOR, typeArg = 'generic') {
  const opts: DetailSetupOpts =
    typeof roleOrOpts === 'object' ? roleOrOpts : { role: roleOrOpts, type: typeArg };
  const role = opts.role ?? Role.OPERATOR;
  const type = opts.type ?? 'generic';
  const calls: string[] = [];
  let healthCalls = 0;
  let deleteCalls = 0;
  let failCluster = opts.failCluster ?? false;
  let failConfig = opts.failConfig ?? false;
  const transport = createRouterTransport((router) => {
    router.service(LogicalClusterService, {
      getCluster: (req) => {
        if (failCluster) {
          throw new ConnectError('cluster missing', Code.NotFound);
        }
        return {
          cluster: testCluster({ id: req.clusterId, type }),
          members: opts.emptyMembers
            ? []
            : [
                testMember(),
                testMember({
                  serverId: 'srv-2',
                  serverName: 'web-02',
                  roles: [],
                  status: ServerStatus.OFFLINE,
                  connected: false,
                }),
              ],
        };
      },
      getClusterHealth: () => {
        healthCalls++;
        return { health: testHealth() };
      },
      listConfigItems: () => {
        if (failConfig) {
          throw new ConnectError('config unavailable', Code.Unavailable);
        }
        return {
          items: opts.emptyItems
            ? []
            : [
                testItem(),
                testItem({
                  id: 'i2',
                  name: 'zeit',
                  kind: 'ntp',
                  roles: ['web'],
                  specJson: '{"servers":["0.pool.ntp.org"],"require_synchronized":true}',
                }),
              ],
          kinds: [
            { kind: 'sysctl', description: 'Kernel parameters', schemaJson: '{}' },
            { kind: 'ntp', description: 'Time', schemaJson: '{}' },
            { kind: 'packages', description: 'Packages', schemaJson: '{}' },
          ],
        };
      },
      getDriftReport: () => ({
        entries: [
          testDrift(),
          testDrift({
            serverId: 'srv-2',
            serverName: 'web-02',
            inSync: false,
            diffs: [{ path: 'values.vm.swappiness', expected: '10', actual: '60' }],
          }),
        ],
        inSync: 1,
        outOfSync: 1,
      }),
      deleteCluster: (req) => {
        deleteCalls++;
        calls.push(`deleteCluster:${req.clusterId}:${req.confirmName}`);
        opts.deleteCluster?.(deleteCalls);
        return {};
      },
      removeMembers: (req) => {
        calls.push(`remove:${req.serverIds.join(',')}`);
        return { members: [] };
      },
      deleteConfigItem: (req) => {
        calls.push(`deleteItem:${req.itemId}`);
        return {};
      },
    });
    router.service(RolloutService, { listRollouts: () => ({ rollouts: [] }) });
  });
  const dialog = {
    confirm: vi.fn(() => of(true)),
    open: vi.fn((comp: unknown) => ({ closed: of(comp === StepUpDialog ? opts.stepUpResult : undefined) })),
  };
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      {
        provide: CLUSTERS_SETTINGS,
        useValue: { ...DEFAULT_CLUSTERS_SETTINGS, detailRefreshMs: opts.detailRefreshMs ?? 0 },
      },
      { provide: ROLLOUTS_SETTINGS, useValue: { ...DEFAULT_ROLLOUTS_SETTINGS, listRefreshMs: 0 } },
    ],
  });
  TestBed.inject(SessionStore).set(create(UserSchema, { username: 'ada', role }));
  const fixture = TestBed.createComponent(ClusterDetail);
  fixture.componentRef.setInput('id', 'c1');
  await settle(fixture, 6);
  const el = fixture.nativeElement as HTMLElement;
  const openTab = async (name: string) => {
    [...el.querySelectorAll<HTMLButtonElement>('[role="tab"]')]
      .find((b) => b.textContent?.trim() === name)!
      .click();
    await settle(fixture);
  };
  return {
    fixture,
    el,
    calls,
    dialog,
    toast,
    openTab,
    getHealthCalls: () => healthCalls,
    getDeleteCalls: () => deleteCalls,
    setFailCluster: (v: boolean) => {
      failCluster = v;
    },
    setFailConfig: (v: boolean) => {
      failConfig = v;
    },
  };
}

const text = (el: Element | null) => el?.textContent?.replace(/\s+/g, ' ').trim() ?? '';

describe('ClusterDetail', () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });
  it.each([
    { type: 'generic', plugin: false },
    { type: 'ceph', plugin: true },
    { type: 'ha-patroni', plugin: true },
  ])('shows the plugin tab for type $type: $plugin', async ({ type, plugin }) => {
    const { el } = await setup(Role.READONLY, type);
    const tabs = [...el.querySelectorAll('[role="tab"]')].map((t) => text(t));
    expect(tabs.includes(TEXTE.clusterPlugins.tab)).toBe(plugin);
  });

  it('shows health, metrics and members', async () => {
    const { el } = await setup();
    expect(text(el.querySelector('h1'))).toBe('web');
    expect(text(el.querySelector('[data-testid="cluster-health"]'))).toBe(T.zustand.beeintraechtigt);
    expect(text(el.querySelector('[data-testid="health-reasons"]'))).toContain('1 member offline');
    const metrics = text(el.querySelector('[data-testid="cluster-metrics"]'));
    expect(metrics).toContain(T.metriken.mitglieder);
    expect(metrics).toContain('12,5');
    const members = [...el.querySelectorAll('[data-testid="member-row"]')].map(text);
    expect(members[0]).toContain('web-01');
    expect(members[0]).toContain('web');
    expect(members[1]).toContain('web-02');
    expect(members[1]).toContain(T.mitglieder.keineRollen);
    expect(members[1]).toContain('Offline');
  });

  it('removes a member after confirmation', async () => {
    const { el, fixture, calls, toast } = await setup();
    el.querySelector<HTMLButtonElement>(`[aria-label="${T.mitglieder.entfernen('web-02')}"]`)!.click();
    await settle(fixture);
    expect(calls).toEqual(['remove:srv-2']);
    expect(toast.success).toHaveBeenCalledWith(T.mitglieder.entfernt('web-02'));
  });

  it('lists configuration items and deletes one', async () => {
    const { el, fixture, calls, openTab } = await setup();
    await openTab(T.tab.konfiguration);
    const items = [...el.querySelectorAll('[data-testid="item-row"]')].map(text);
    expect(items[0]).toContain('zeit');
    expect(items[0]).toContain(T.inhalt.ntp(1, true));
    expect(items[0]).toContain(T.konfiguration.nurRollen('web'));
    expect(items[1]).toContain('kernel');
    expect(items[1]).toContain(T.inhalt.sysctl(2));
    expect(items[1]).toContain(T.konfiguration.alleMitglieder);
    el.querySelector<HTMLButtonElement>(`[aria-label="${T.konfiguration.loeschen('kernel')}"]`)!.click();
    await settle(fixture);
    expect(calls).toEqual(['deleteItem:i1']);
  });

  it('shows the drift report with differences', async () => {
    const { el, openTab } = await setup();
    // Hidden tabs are not mounted before they are opened.
    expect(el.querySelector('app-drift-panel')).toBeNull();
    expect(el.querySelector('app-rollout-list')).toBeNull();
    await openTab(T.tab.drift);
    expect(el.querySelector('app-drift-panel')).not.toBeNull();
    const rows = [...el.querySelectorAll('[data-testid="drift-row"]')].map(text);
    expect(rows[0]).toContain('web-02');
    expect(rows[0]).toContain(T.drift.abweichung);
    expect(rows[0]).toContain('values.vm.swappiness');
    expect(rows[1]).toContain(T.drift.synchron);
    expect(text(el.querySelector('[data-testid="drift-summary"]'))).toBe(
      T.drift.zusammenfassung(1, 1, 0, 0),
    );
    const buttons = [...el.querySelectorAll('button')].map(label);
    expect(buttons).toContain(T.drift.pruefen);
    expect(buttons).toContain(T.drift.angleichen);
  });

  it('is read-only for viewers', async () => {
    const { el, openTab } = await setup(Role.READONLY);
    const buttons = () => [...el.querySelectorAll('button')].map(label);
    expect(buttons()).not.toContain(T.mitglieder.hinzufuegen);
    expect(buttons()).not.toContain(T.bearbeiten);
    expect(el.querySelector(`[aria-label="${T.weitereAktionen}"]`)).toBeNull();
    await openTab(T.tab.drift);
    expect(buttons()).not.toContain(T.drift.pruefen);
  });

  it('opens "Rollout starten" with members and roles in the rollouts tab', async () => {
    const { el, dialog, openTab } = await setup();
    await openTab(T.tab.rollouts);
    el.querySelector<HTMLButtonElement>('[data-testid="start-rollout"]')!.click();
    expect(dialog.open).toHaveBeenCalledWith(StartRolloutDialog, {
      data: {
        cluster: { id: 'c1', name: testCluster().name, roles: ['web'] },
        servers: [
          { id: 'srv-1', name: 'web-01' },
          { id: 'srv-2', name: 'web-02' },
        ],
        canReboot: false,
      },
    });
  });

  it('hides "Rollout starten" for viewers', async () => {
    const { el, openTab } = await setup(Role.READONLY);
    await openTab(T.tab.rollouts);
    expect(el.querySelector('[data-testid="start-rollout"]')).toBeNull();
  });

  it('offers deletion to admins only and passes canReboot for admins', async () => {
    const admin = await setup(Role.ADMIN);
    expect(admin.el.querySelector(`[aria-label="${T.weitereAktionen}"]`)).not.toBeNull();
    await admin.openTab(T.tab.rollouts);
    admin.el.querySelector<HTMLButtonElement>('[data-testid="start-rollout"]')!.click();
    expect(admin.dialog.open).toHaveBeenCalledWith(StartRolloutDialog, {
      data: expect.objectContaining({ canReboot: true }),
    });

    TestBed.resetTestingModule();
    const operator = await setup(Role.OPERATOR);
    expect(operator.el.querySelector(`[aria-label="${T.weitereAktionen}"]`)).toBeNull();
  });

  it('deletes cluster after StepUp MFA challenge and retries once', async () => {
    const { fixture, dialog, toast, getDeleteCalls } = await setup({
      role: Role.ADMIN,
      stepUpResult: true,
      deleteCluster: (call) => {
        if (call === 1) {
          throw new ConnectError('fresh second factor required: delete cluster', Code.PermissionDenied);
        }
      },
    });
    const navigate = vi.spyOn(TestBed.inject(Router), 'navigate').mockResolvedValue(true);
    const inst = fixture.componentInstance as unknown as { remove: () => Promise<void> };
    await inst.remove();

    expect(dialog.confirm).toHaveBeenCalled();
    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(getDeleteCalls()).toBe(2);
    expect(toast.success).toHaveBeenCalledWith(T.geloescht('web'));
    expect(navigate).toHaveBeenCalledWith(['/clusters']);
  });

  it('suppresses StepUpCanceledError when deleting cluster is cancelled during MFA', async () => {
    const { fixture, dialog, toast, getDeleteCalls } = await setup({
      role: Role.ADMIN,
      stepUpResult: undefined,
      deleteCluster: () => {
        throw new ConnectError('fresh second factor required: delete cluster', Code.PermissionDenied);
      },
    });
    const navigate = vi.spyOn(TestBed.inject(Router), 'navigate').mockResolvedValue(true);
    const inst = fixture.componentInstance as unknown as { remove: () => Promise<void> };
    await inst.remove();

    expect(dialog.open).toHaveBeenCalledWith(StepUpDialog);
    expect(getDeleteCalls()).toBe(1);
    expect(toast.error).not.toHaveBeenCalled();
    expect(toast.success).not.toHaveBeenCalled();
    expect(navigate).not.toHaveBeenCalled();
  });

  it('toasts error when deleteCluster fails with non-MFA error', async () => {
    const { fixture, toast } = await setup({
      role: Role.ADMIN,
      deleteCluster: () => {
        throw new ConnectError('cluster protected', Code.FailedPrecondition);
      },
    });
    const inst = fixture.componentInstance as unknown as { remove: () => Promise<void> };
    await inst.remove();
    expect(toast.error).toHaveBeenCalledWith(expect.any(String), { title: T.loeschenFehlerTitel });
  });

  it('shows empty states and load/config error retries', async () => {
    const empty = await setup({ emptyMembers: true, emptyItems: true });
    expect(empty.el.textContent).toContain(T.mitglieder.leerTitel);
    await empty.openTab(T.tab.konfiguration);
    expect(empty.el.textContent).toContain(T.konfiguration.leerTitel);

    TestBed.resetTestingModule();
    const errored = await setup({ failCluster: true, failConfig: true });
    expect(errored.el.textContent).toContain(T.ladeFehlerDetail);
    errored.setFailCluster(false);
    errored.setFailConfig(false);
    errored.el.querySelector<HTMLButtonElement>('z-alert button')!.click();
    await settle(errored.fixture, 6);
    expect(errored.el.textContent).not.toContain(T.ladeFehlerDetail);
    expect(text(errored.el.querySelector('h1'))).toBe('web');
  });

  it('polls health while visible, pauses when hidden, and cleans up on destroy', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    let visibility: DocumentVisibilityState = 'visible';
    vi.spyOn(document, 'visibilityState', 'get').mockImplementation(() => visibility);

    const { fixture, getHealthCalls } = await setup({ detailRefreshMs: 1000 });
    const initial = getHealthCalls();

    vi.advanceTimersByTime(1000);
    await settle(fixture, 4);
    expect(getHealthCalls()).toBe(initial + 1);

    visibility = 'hidden';
    document.dispatchEvent(new Event('visibilitychange'));
    vi.advanceTimersByTime(3000);
    await settle(fixture, 4);
    expect(getHealthCalls()).toBe(initial + 1);

    visibility = 'visible';
    document.dispatchEvent(new Event('visibilitychange'));
    await settle(fixture, 4);
    expect(getHealthCalls()).toBe(initial + 2);

    fixture.destroy();
    vi.advanceTimersByTime(3000);
    await settle(fixture, 2);
    expect(getHealthCalls()).toBe(initial + 2);
  });

  it('resets opened tabs and cancels stale member removal when id changes', async () => {
    const { fixture, el, calls, dialog, toast, openTab } = await setup();
    await openTab(T.tab.drift);
    expect(el.querySelector('app-drift-panel')).not.toBeNull();

    const confirm$ = new Subject<boolean>();
    dialog.confirm.mockReturnValue(confirm$.asObservable());

    const inst = fixture.componentInstance as unknown as {
      memberRows: () => { serverId: string; name: string }[];
      removeMember: (row: { serverId: string; name: string }) => Promise<void>;
    };
    const removePromise = inst.removeMember(inst.memberRows()[0]);
    fixture.componentRef.setInput('id', 'c2');
    await settle(fixture, 6);
    expect(el.querySelector('app-drift-panel')).toBeNull();

    confirm$.next(true);
    confirm$.complete();
    await removePromise;
    await settle(fixture);
    expect(calls).toEqual([]);
    expect(toast.success).not.toHaveBeenCalled();
  });
});
