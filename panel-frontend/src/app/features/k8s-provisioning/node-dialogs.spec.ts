import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { createRouterTransport } from '@connectrpc/connect';
import {
  ProvisioningService,
  type ProvPlanRemoveRequest,
  type ProvPlanUpgradeRequest,
} from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { RemoveNodesDialog, initServerId } from './remove-nodes-dialog';
import { find, settle, typeInto } from './spec-helpers';
import { testDistribution, testPlan } from './testing';
import { UpgradeDialog } from './upgrade-dialog';

const NODES = [
  { serverId: 'srv-1', serverName: 'cp-1', nodeName: 'cp-1', role: 'control-plane' },
  { serverId: 'srv-2', serverName: 'w-1', nodeName: 'w-1', role: 'worker' },
];

function setup(data: unknown) {
  const removes: ProvPlanRemoveRequest[] = [];
  const upgrades: ProvPlanUpgradeRequest[] = [];
  const ref = { close: vi.fn() };
  const transport = createRouterTransport((router) =>
    router.service(ProvisioningService, {
      getDistributions: () => ({
        distributions: [
          testDistribution({
            versions: ['v1.32.1+k3s1', 'v1.31.4+k3s1', 'v1.30.10+k3s1', 'v1.30.8+k3s1'],
          }),
        ],
      }),
      planRemove: (req) => {
        removes.push(req);
        return { plan: testPlan({ operation: 'remove', destructive: true }) };
      },
      planUpgrade: (req) => {
        upgrades.push(req);
        return { plan: testPlan({ operation: 'upgrade', targetVersion: req.targetVersion }) };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: data },
      { provide: CONNECT_TRANSPORT, useValue: transport },
    ],
  });
  return { ref, removes, upgrades };
}

describe('RemoveNodesDialog', () => {
  it('finds the init server', () => {
    expect(initServerId(NODES)).toBe('srv-1');
    expect(initServerId([])).toBe('');
  });

  it('protects the init server and plans the removal of the picked nodes', async () => {
    const { ref, removes } = setup({ clusterId: 'cl-1', clusterName: 'prod', nodes: NODES });
    const fixture = TestBed.createComponent(RemoveNodesDialog);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    const boxes = el.querySelectorAll<HTMLInputElement>('input[type="checkbox"]');
    expect(boxes[0].disabled).toBe(true);
    find<HTMLButtonElement>(el, '[data-testid="remove-plan"]').click();
    await settle(fixture);
    expect(el.textContent).toContain('Wähle mindestens einen Knoten aus.');
    expect(removes.length).toBe(0);
    boxes[1].click();
    await settle(fixture);
    find<HTMLButtonElement>(el, '[data-testid="remove-plan"]').click();
    await settle(fixture);
    expect(removes[0]).toMatchObject({ clusterId: 'cl-1', serverIds: ['srv-2'] });
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ destructive: true }));
  });
});

describe('UpgradeDialog', () => {
  it('offers newer versions and plans with the strategy', async () => {
    const { ref, upgrades } = setup({
      clusterId: 'cl-1',
      clusterName: 'prod',
      distribution: 'k3s',
      currentVersion: 'v1.30.8+k3s1',
    });
    const fixture = TestBed.createComponent(UpgradeDialog);
    await settle(fixture, 6);
    const el = fixture.nativeElement as HTMLElement;
    const select = find<HTMLSelectElement>(el, '#k8s-upgrade-target');
    expect([...select.options].map((o) => o.value)).toEqual(['v1.31.4+k3s1', 'v1.30.10+k3s1']);
    typeInto(find<HTMLInputElement>(el, '#k8s-upgrade-batchSize'), '0');
    await settle(fixture);
    find<HTMLButtonElement>(el, '[data-testid="upgrade-plan"]').click();
    await settle(fixture);
    expect(upgrades.length).toBe(0);
    expect(el.textContent).toContain('Gib eine ganze Zahl von 1 bis');

    typeInto(find<HTMLInputElement>(el, '#k8s-upgrade-batchSize'), '2');
    typeInto(select, 'v1.30.10+k3s1');
    await settle(fixture);
    find<HTMLButtonElement>(el, '[data-testid="upgrade-plan"]').click();
    await settle(fixture);
    expect(upgrades[0]).toMatchObject({
      clusterId: 'cl-1',
      targetVersion: 'v1.30.10+k3s1',
      strategy: { batchSize: 2, maxFailures: 0, pauseBetweenSeconds: 30, healthWaitSeconds: 0 },
    });
    expect(ref.close).toHaveBeenCalled();
  });

  it('says when no upgrade is allowed', async () => {
    setup({
      clusterId: 'cl-1',
      clusterName: 'prod',
      distribution: 'k3s',
      currentVersion: 'v1.32.1+k3s1',
    });
    const fixture = TestBed.createComponent(UpgradeDialog);
    await settle(fixture, 6);
    expect(
      (fixture.nativeElement as HTMLElement).querySelector('[data-testid="upgrade-no-target"]'),
    ).not.toBeNull();
  });
});
