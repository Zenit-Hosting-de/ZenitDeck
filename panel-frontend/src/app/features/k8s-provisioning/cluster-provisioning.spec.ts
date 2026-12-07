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
} from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { ClusterProvisioning } from './cluster-provisioning';
import { PlanConfirmDialog } from './plan-confirm-dialog';
import { buttonByText, find, settle } from './spec-helpers';
import { testPlan, testRun, testSnapshot } from './testing';

const NODES = [
  { serverId: 'srv-1', serverName: 'cp-1', nodeName: 'cp-1', role: 'control-plane' },
  { serverId: 'srv-2', serverName: 'w-1', nodeName: 'w-1', role: 'worker' },
];

interface Options {
  role?: Role;
  origin?: string;
  runs?: ReturnType<typeof testRun>[];
}

async function setup(options: Options = {}) {
  const restores: ProvRestoreSnapshotRequest[] = [];
  const transport = createRouterTransport((router) =>
    router.service(ProvisioningService, {
      listProvisioningRuns: () => ({ runs: options.runs ?? [] }),
      listSnapshots: () => ({ snapshots: [testSnapshot()] }),
      restoreSnapshot: (req) => {
        restores.push(req);
        return {
          plan: testPlan({ runId: 'run-r', operation: 'restore', destructive: true }),
        };
      },
      getProvisioningRun: () => ({ run: testRun({ status: ProvRunStatus.RUNNING }) }),
    }),
  );
  const opened: { component: unknown; data: unknown }[] = [];
  const dialog = {
    confirm: vi.fn(() => of(true)),
    open: vi.fn((component: unknown, config: { data: unknown }) => {
      opened.push({ component, data: config.data });
      return { closed: of(undefined) };
    }),
  };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn() } },
    ],
  });
  TestBed.inject(SessionStore).set(
    create(UserSchema, { id: 'u1', username: 'ada', role: options.role ?? Role.ADMIN }),
  );
  const fixture = TestBed.createComponent(ClusterProvisioning);
  fixture.componentRef.setInput('clusterId', 'cl-1');
  fixture.componentRef.setInput('clusterName', 'prod');
  fixture.componentRef.setInput('distribution', 'k3s');
  fixture.componentRef.setInput('version', 'v1.30.8+k3s1');
  fixture.componentRef.setInput('origin', options.origin ?? 'provisioned');
  fixture.componentRef.setInput('nodes', NODES);
  await settle(fixture, 6);
  return { fixture, el: fixture.nativeElement as HTMLElement, opened, restores };
}

describe('ClusterProvisioning', () => {
  it('only shows a note for imported clusters', async () => {
    const { el } = await setup({ origin: 'imported' });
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

  it('shows a running run when it opens', async () => {
    const { el } = await setup({ runs: [testRun({ status: ProvRunStatus.RUNNING })] });
    expect(el.querySelector('[data-testid="run-progress"]')).not.toBeNull();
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
