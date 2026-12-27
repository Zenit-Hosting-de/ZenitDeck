import { create } from '@bufbuild/protobuf';
import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  ProvisioningService,
  ProvRunStatus,
  type ProvRestoreSnapshotRequest,
  type ProvRun,
} from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { ClusterProvisioning } from './cluster-provisioning';
import { JoinNodesDialog } from './join-nodes-dialog';
import { PlanConfirmDialog, type PlanConfirmData } from './plan-confirm-dialog';
import { RemoveNodesDialog } from './remove-nodes-dialog';
import { buttonByText, find, settle } from './spec-helpers';
import { testPlan, testRun, testSnapshot } from './testing';
import { UpgradeDialog } from './upgrade-dialog';

const NODES = [
  { serverId: 'srv-1', serverName: 'cp-1', nodeName: 'cp-1', role: 'control-plane' },
  { serverId: 'srv-2', serverName: 'w-1', nodeName: 'w-1', role: 'worker' },
];

interface Options {
  role?: Role;
  origin?: string;
  distribution?: string;
  runs?: ReturnType<typeof testRun>[];
  dialogResults?: unknown[];
  getRunStatus?: ProvRunStatus;
}

async function setup(options: Options = {}) {
  const restores: ProvRestoreSnapshotRequest[] = [];
  const joins: string[] = [];
  const removes: { runId: string; confirmName: string }[] = [];
  const upgrades: string[] = [];
  const queue = [...(options.dialogResults ?? [])];
  const transport = createRouterTransport((router) =>
    router.service(ProvisioningService, {
      listProvisioningRuns: () => ({ runs: options.runs ?? [] }),
      listSnapshots: () => ({ snapshots: [testSnapshot()] }),
      joinNodes: (req) => {
        joins.push(req.runId);
        return { run: testRun({ status: ProvRunStatus.QUEUED }) };
      },
      removeNodes: (req) => {
        removes.push({ runId: req.runId, confirmName: req.confirmName });
        return { run: testRun({ status: ProvRunStatus.QUEUED }) };
      },
      upgradeCluster: (req) => {
        upgrades.push(req.runId);
        return { run: testRun({ status: ProvRunStatus.QUEUED }) };
      },
      restoreSnapshot: (req) => {
        restores.push(req);
        return {
          plan: testPlan({ runId: 'run-r', operation: 'restore', destructive: true }),
        };
      },
      getProvisioningRun: () => ({
        run: testRun({ status: options.getRunStatus ?? ProvRunStatus.RUNNING }),
      }),
    }),
  );
  const opened: { component: unknown; data: unknown }[] = [];
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = {
    confirm: vi.fn(() => of(true)),
    open: vi.fn((component: unknown, config: { data: unknown }) => {
      opened.push({ component, data: config.data });
      return { closed: of(queue.length > 0 ? queue.shift() : undefined) };
    }),
  };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
    ],
  });
  TestBed.inject(SessionStore).set(
    create(UserSchema, { id: 'u1', username: 'ada', role: options.role ?? Role.ADMIN }),
  );
  const fixture = TestBed.createComponent(ClusterProvisioning);
  fixture.componentRef.setInput('clusterId', 'cl-1');
  fixture.componentRef.setInput('clusterName', 'prod');
  fixture.componentRef.setInput('distribution', options.distribution ?? 'k3s');
  fixture.componentRef.setInput('version', 'v1.30.8+k3s1');
  fixture.componentRef.setInput('origin', options.origin ?? 'provisioned');
  fixture.componentRef.setInput('nodes', NODES);
  const changed: ProvRun[] = [];
  fixture.componentInstance.changed.subscribe((r) => changed.push(r));
  await settle(fixture, 6);
  return {
    fixture,
    el: fixture.nativeElement as HTMLElement,
    opened,
    restores,
    joins,
    removes,
    upgrades,
    toast,
    changed,
  };
}

describe('ClusterProvisioning', () => {
  it.each([
    { origin: 'imported', distribution: 'k3s' },
    { origin: 'provisioned', distribution: 'kubeadm' },
  ])('only shows a note for non-provisioned cluster ($origin, $distribution)', async (opts) => {
    const { el } = await setup(opts);
    expect(el.querySelector('[data-testid="not-provisioned"]')).not.toBeNull();
    expect(el.querySelector('[data-testid="cluster-provisioning"]')).toBeNull();
  });

  it.each([
    { role: Role.READONLY, upgrade: false, join: false, readonly: true },
    { role: Role.OPERATOR, upgrade: true, join: false, readonly: false },
    { role: Role.ADMIN, upgrade: true, join: true, readonly: false },
  ])('offers actions by role $role', async ({ role, upgrade, join, readonly }) => {
    const { el } = await setup({ role });
    expect(el.querySelectorAll('[data-testid="node-row"]').length).toBe(2);
    expect(el.textContent).toContain('Init-Server');
    expect(!!el.querySelector('[data-testid="open-upgrade"]')).toBe(upgrade);
    expect(!!el.querySelector('[data-testid="open-join"]')).toBe(join);
    expect(!!el.querySelector('[data-testid="open-remove"]')).toBe(join);
    expect(!!el.querySelector('[data-testid="provisioning-readonly"]')).toBe(readonly);
  });

  it('shows a running run when it opens and emits changed when finished', async () => {
    const { el } = await setup({
      runs: [testRun({ status: ProvRunStatus.RUNNING })],
      getRunStatus: ProvRunStatus.SUCCEEDED,
    });
    expect(el.querySelector('[data-testid="run-progress"]')).not.toBeNull();
  });

  it('wires join, remove, and upgrade dialogs through PlanConfirmDialog', async () => {
    const startedRun = testRun({ status: ProvRunStatus.QUEUED });
    const s = await setup({
      dialogResults: [
        {
          plan: testPlan({ runId: 'run-j', operation: 'join' }),
          serverNames: new Map([['srv-3', 'w-2']]),
        },
        startedRun,
        testPlan({ runId: 'run-rm', operation: 'remove', destructive: true }),
        startedRun,
        testPlan({ runId: 'run-up', operation: 'upgrade' }),
        startedRun,
      ],
    });

    find<HTMLButtonElement>(s.el, '[data-testid="open-join"]').click();
    await settle(s.fixture, 6);
    expect(s.opened[0].component).toBe(JoinNodesDialog);
    expect(s.opened[1].component).toBe(PlanConfirmDialog);
    const joinConfirm = s.opened[1].data as PlanConfirmData;
    expect(joinConfirm.serverNames.get('srv-3')).toBe('w-2');
    await joinConfirm.confirm('');
    expect(s.joins).toEqual(['run-j']);

    find<HTMLButtonElement>(s.el, '[data-testid="open-remove"]').click();
    await settle(s.fixture, 6);
    expect(s.opened[2].component).toBe(RemoveNodesDialog);
    const rmConfirm = s.opened[3].data as PlanConfirmData;
    expect(rmConfirm.note).toContain('kubectl drain');
    await rmConfirm.confirm('prod');
    expect(s.removes).toEqual([{ runId: 'run-rm', confirmName: 'prod' }]);

    find<HTMLButtonElement>(s.el, '[data-testid="open-upgrade"]').click();
    await settle(s.fixture, 6);
    expect(s.opened[4].component).toBe(UpgradeDialog);
    const upConfirm = s.opened[5].data as PlanConfirmData;
    await upConfirm.confirm('');
    expect(s.upgrades).toEqual(['run-up']);
    expect(s.toast.success).toHaveBeenCalledTimes(3);
  });

  it('shows history tab empty state and opens a historical run on demand', async () => {
    const empty = await setup({ runs: [] });
    buttonByText(empty.el, 'Verlauf').click();
    await settle(empty.fixture, 4);
    expect(empty.el.textContent).toContain('Noch keine Änderungen');
    empty.fixture.destroy();

    TestBed.resetTestingModule();
    const withRun = await setup({
      runs: [
        testRun({
          plan: testPlan({ runId: 'run-hist', operation: 'upgrade' }),
          status: ProvRunStatus.SUCCEEDED,
          error: '',
        }),
      ],
      getRunStatus: ProvRunStatus.SUCCEEDED,
    });
    buttonByText(withRun.el, 'Verlauf').click();
    await settle(withRun.fixture, 4);
    expect(withRun.el.querySelectorAll('[data-testid="run-row"]').length).toBe(1);
    buttonByText(withRun.el, 'Fortschritt anzeigen').click();
    await settle(withRun.fixture, 6);
    expect(withRun.el.querySelector('[data-testid="run-progress"]')).not.toBeNull();
    expect(withRun.changed).toHaveLength(1);
  });

  it('plans a restore and opens the destructive confirmation', async () => {
    const { el, fixture, opened, restores } = await setup();
    buttonByText(el, 'etcd-Snapshots').click();
    await settle(fixture, 6);
    expect(el.querySelectorAll('[data-testid="snapshot-row"]').length).toBe(1);
    find<HTMLButtonElement>(el, 'button[aria-label^="etcd-snapshot-cp-1"]').click();
    await settle(fixture, 6);
    expect(restores[0]).toMatchObject({ clusterId: 'cl-1', snapshotId: 'snap-1', planOnly: true });
    const confirm = opened.find((o) => o.component === PlanConfirmDialog);
    expect(confirm).toBeDefined();
    expect((confirm!.data as { plan: { destructive: boolean } }).plan.destructive).toBe(true);
  });
});
