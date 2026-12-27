import { TestBed } from '@angular/core/testing';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import type { ProvRun, ProvSnapshot } from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { CreateSnapshotDialog } from './create-snapshot-dialog';
import { DEFAULT_K8S_PROVISIONING_SETTINGS, K8S_PROVISIONING_SETTINGS } from './k8s-provisioning-settings';
import { PlanConfirmDialog, type PlanConfirmData } from './plan-confirm-dialog';
import { ProvisioningApi } from './provisioning-api';
import { SnapshotsPanel } from './snapshots-panel';
import { buttonByText, find, settle } from './spec-helpers';
import { testPlan, testRun, testSnapshot } from './testing';

interface Options {
  canOperate?: boolean;
  canRestore?: boolean;
  refreshMs?: number;
  listImpl?: () => Promise<{ snapshots: ProvSnapshot[]; syncedAt?: ReturnType<typeof timestampFromDate> }>;
  planRestoreImpl?: (clusterId: string, snapshotId: string) => Promise<ReturnType<typeof testPlan>>;
  dialogResults?: (ProvRun | undefined)[];
}

function setup(options: Options = {}) {
  const queue = [...(options.dialogResults ?? [undefined])];
  const opened: { component: unknown; data: unknown }[] = [];
  const dialog = {
    open: vi.fn((component: unknown, config: { data: unknown }) => {
      opened.push({ component, data: config.data });
      return { closed: of(queue.length > 0 ? queue.shift() : undefined) };
    }),
  };
  const toast = { success: vi.fn(), error: vi.fn() };
  const api = {
    listSnapshots: vi.fn(
      options.listImpl ??
        (async () => ({
          snapshots: [
            testSnapshot({
              id: 'snap-old',
              name: 'etcd-old',
              createdAt: timestampFromDate(new Date('2026-12-06T06:00:00Z')),
            }),
            testSnapshot({
              id: 'snap-new',
              name: 'etcd-new',
              createdAt: timestampFromDate(new Date('2026-12-07T08:00:00Z')),
            }),
          ],
          syncedAt: timestampFromDate(new Date('2026-12-07T08:05:00Z')),
        })),
    ),
    planRestore: vi.fn(
      options.planRestoreImpl ??
        (async () => testPlan({ runId: 'run-r', operation: 'restore', destructive: true })),
    ),
    restoreSnapshot: vi.fn(async () => testRun({ jobId: 'job-r' })),
  };
  TestBed.configureTestingModule({
    providers: [
      { provide: ProvisioningApi, useValue: api },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      {
        provide: K8S_PROVISIONING_SETTINGS,
        useValue: { ...DEFAULT_K8S_PROVISIONING_SETTINGS, snapshotRefreshMs: options.refreshMs ?? 0 },
      },
    ],
  });
  const fixture = TestBed.createComponent(SnapshotsPanel);
  fixture.componentRef.setInput('clusterId', 'cl-1');
  fixture.componentRef.setInput('clusterName', 'prod');
  fixture.componentRef.setInput('canOperate', options.canOperate ?? false);
  fixture.componentRef.setInput('canRestore', options.canRestore ?? false);
  fixture.componentRef.setInput('serverNames', new Map([['srv-1', 'cp-1']]));
  const started: ProvRun[] = [];
  fixture.componentInstance.runStarted.subscribe((r) => started.push(r));
  return { fixture, el: fixture.nativeElement as HTMLElement, api, dialog, toast, opened, started };
}

describe('SnapshotsPanel', () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it('shows skeletons while snapshots are loading', async () => {
    let resolveList!: (val: { snapshots: ProvSnapshot[] }) => void;
    const { fixture, el } = setup({
      listImpl: () =>
        new Promise((resolve) => {
          resolveList = resolve;
        }),
    });
    fixture.detectChanges();
    expect(el.querySelectorAll('z-skeleton').length).toBe(3);
    resolveList({ snapshots: [] });
    await settle(fixture);
    expect(el.querySelectorAll('z-skeleton').length).toBe(0);
  });

  it('shows an error alert and retries on button click', async () => {
    let calls = 0;
    const { fixture, el, api } = setup({
      listImpl: async () => {
        calls++;
        if (calls === 1) {
          throw new ConnectError('agent down', Code.Unavailable);
        }
        return { snapshots: [testSnapshot()] };
      },
    });
    await settle(fixture);
    expect(el.textContent).toContain('Die Snapshots konnten nicht geladen werden.');
    buttonByText(el, 'Erneut laden').click();
    await settle(fixture);
    expect(api.listSnapshots).toHaveBeenCalledTimes(2);
    expect(el.querySelectorAll('[data-testid="snapshot-row"]').length).toBe(1);
  });

  it.each([
    { canOperate: false, canRestore: false, hasCreate: false },
    { canOperate: true, canRestore: false, hasCreate: true },
  ])(
    'shows empty state with create action gated by canOperate=$canOperate',
    async ({ canOperate, canRestore, hasCreate }) => {
      const { fixture, el } = setup({
        canOperate,
        canRestore,
        listImpl: async () => ({ snapshots: [] }),
      });
      await settle(fixture);
      expect(el.textContent).toContain('Noch keine Snapshots');
      const createButtons = [...el.querySelectorAll('button')].filter((b) =>
        b.textContent?.includes('Snapshot erstellen'),
      );
      expect(createButtons.length > 0).toBe(hasCreate);
    },
  );

  it.each([
    { role: 'READONLY', canOperate: false, canRestore: false },
    { role: 'OPERATOR', canOperate: true, canRestore: false },
    { role: 'ADMIN', canOperate: true, canRestore: true },
  ])('enforces RBAC actions for $role', async ({ canOperate, canRestore }) => {
    const { fixture, el } = setup({ canOperate, canRestore });
    await settle(fixture);
    expect(!!el.querySelector('[data-testid="snapshot-open"]')).toBe(canOperate);
    expect(el.querySelectorAll('button[aria-label$="wiederherstellen"]').length).toBe(
      canRestore ? 2 : 0,
    );
    const names = [...el.querySelectorAll('[data-testid="snapshot-row"] .z-mono')].map((n) =>
      n.textContent?.trim(),
    );
    expect(names).toEqual(['etcd-new', 'etcd-old']);
    expect(el.querySelector('[data-testid="snapshots-synced"]')?.textContent).toContain(
      'Abgeglichen',
    );
  });

  it('opens CreateSnapshotDialog and emits runStarted only when a run is returned', async () => {
    const createdRun = testRun({ jobId: 'job-snap' });
    const { fixture, el, opened, toast, started } = setup({
      canOperate: true,
      dialogResults: [createdRun, undefined],
    });
    await settle(fixture);
    find<HTMLButtonElement>(el, '[data-testid="snapshot-open"]').click();
    await settle(fixture);
    expect(opened[0]).toMatchObject({
      component: CreateSnapshotDialog,
      data: { clusterId: 'cl-1', clusterName: 'prod' },
    });
    expect(toast.success).toHaveBeenCalledTimes(1);
    expect(started).toEqual([createdRun]);

    find<HTMLButtonElement>(el, '[data-testid="snapshot-open"]').click();
    await settle(fixture);
    expect(toast.success).toHaveBeenCalledTimes(1);
    expect(started).toHaveLength(1);
  });

  it('plans a restore, wires PlanConfirmDialog confirm callback, and handles cancel', async () => {
    const restoredRun = testRun({ jobId: 'job-r' });
    const { fixture, el, api, opened, toast, started } = setup({
      canOperate: true,
      canRestore: true,
      dialogResults: [restoredRun, undefined],
    });
    await settle(fixture);
    find<HTMLButtonElement>(el, 'button[aria-label="etcd-new wiederherstellen"]').click();
    await settle(fixture);

    expect(api.planRestore).toHaveBeenCalledWith('cl-1', 'snap-new');
    expect(opened[0].component).toBe(PlanConfirmDialog);
    const data = opened[0].data as PlanConfirmData;
    expect(data.clusterName).toBe('prod');
    await data.confirm('prod');
    expect(api.restoreSnapshot).toHaveBeenCalledWith('cl-1', 'snap-new', 'run-r', 'prod');
    expect(toast.success).toHaveBeenCalledTimes(1);
    expect(started).toEqual([restoredRun]);

    find<HTMLButtonElement>(el, 'button[aria-label="etcd-old wiederherstellen"]').click();
    await settle(fixture);
    expect(toast.success).toHaveBeenCalledTimes(1);
    expect(started).toHaveLength(1);
  });

  it('toasts an error when planRestore fails and guards concurrent restore planning', async () => {
    let rejectPlan!: (err: Error) => void;
    const { fixture, el, api, dialog, toast } = setup({
      canOperate: true,
      canRestore: true,
      planRestoreImpl: () =>
        new Promise((_, reject) => {
          rejectPlan = reject;
        }),
    });
    await settle(fixture);
    const btn = find<HTMLButtonElement>(el, 'button[aria-label="etcd-new wiederherstellen"]');
    btn.click();
    find<HTMLButtonElement>(el, 'button[aria-label="etcd-old wiederherstellen"]').click();
    await settle(fixture, 1);
    expect(api.planRestore).toHaveBeenCalledTimes(1);

    rejectPlan(new ConnectError('snapshot missing', Code.NotFound));
    await settle(fixture);
    expect(dialog.open).not.toHaveBeenCalled();
    expect(toast.error).toHaveBeenCalledWith('snapshot missing', {
      title: expect.stringContaining('nicht mehr'),
    });
  });

  it('reloads manually and stops periodic refresh interval on destroy', async () => {
    vi.useFakeTimers();
    const { fixture, api } = setup({ refreshMs: 1000 });
    fixture.detectChanges();
    await vi.waitFor(() => expect(api.listSnapshots).toHaveBeenCalledTimes(1));

    fixture.componentInstance.reload();
    fixture.detectChanges();
    await vi.waitFor(() => expect(api.listSnapshots).toHaveBeenCalledTimes(2));

    await vi.advanceTimersByTimeAsync(1000);
    fixture.detectChanges();
    await vi.waitFor(() => expect(api.listSnapshots).toHaveBeenCalledTimes(3));

    fixture.destroy();
    await vi.advanceTimersByTimeAsync(3000);
    expect(api.listSnapshots).toHaveBeenCalledTimes(3);
  });
});
