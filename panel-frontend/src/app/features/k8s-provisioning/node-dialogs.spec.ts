import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  ProvisioningService,
  type ProvPlan,
  type ProvPlanRemoveRequest,
  type ProvPlanUpgradeRequest,
} from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { TEXTE } from '../../i18n/texte';
import { RemoveNodesDialog, initServerId } from './remove-nodes-dialog';
import { buttonByText, find, settle, typeInto } from './spec-helpers';
import { testDistribution, testPlan } from './testing';
import { UpgradeDialog } from './upgrade-dialog';

const NODES = [
  { serverId: 'srv-1', serverName: 'cp-1', nodeName: 'cp-1', role: 'control-plane' },
  { serverId: 'srv-2', serverName: 'w-1', nodeName: 'w-1', role: 'worker' },
];

interface SetupOptions {
  getDistributions?: () => Promise<{ distributions: ReturnType<typeof testDistribution>[] }>;
  planRemoveImpl?: (req: ProvPlanRemoveRequest) => Promise<{ plan: ProvPlan }>;
  planUpgradeImpl?: (req: ProvPlanUpgradeRequest) => Promise<{ plan: ProvPlan }>;
}

function setup(data: unknown, options: SetupOptions = {}) {
  const removes: ProvPlanRemoveRequest[] = [];
  const upgrades: ProvPlanUpgradeRequest[] = [];
  const ref = { close: vi.fn() };
  const transport = createRouterTransport((router) =>
    router.service(ProvisioningService, {
      getDistributions:
        options.getDistributions ??
        (() => ({
          distributions: [
            testDistribution({
              versions: ['v1.32.1+k3s1', 'v1.31.4+k3s1', 'v1.30.10+k3s1', 'v1.30.8+k3s1'],
            }),
          ],
        })),
      planRemove: async (req) => {
        removes.push(req);
        if (options.planRemoveImpl) {
          return options.planRemoveImpl(req);
        }
        return { plan: testPlan({ operation: 'remove', destructive: true }) };
      },
      planUpgrade: async (req) => {
        upgrades.push(req);
        if (options.planUpgradeImpl) {
          return options.planUpgradeImpl(req);
        }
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

  it('shows empty message when there are no nodes and falls back to serverName', async () => {
    setup({ clusterId: 'cl-1', clusterName: 'prod', nodes: [] });
    const emptyFixture = TestBed.createComponent(RemoveNodesDialog);
    await settle(emptyFixture);
    expect((emptyFixture.nativeElement as HTMLElement).textContent).toContain(
      'Der Cluster hat keine Knoten',
    );

    TestBed.resetTestingModule();
    setup({
      clusterId: 'cl-1',
      clusterName: 'prod',
      nodes: [{ serverId: 'srv-2', serverName: 'worker-fallback', nodeName: '', role: 'worker' }],
    });
    const fallbackFixture = TestBed.createComponent(RemoveNodesDialog);
    await settle(fallbackFixture);
    expect((fallbackFixture.nativeElement as HTMLElement).textContent).toContain('worker-fallback');
  });

  it('allows unchecking a node, canceling, and handles planRemove errors', async () => {
    const { ref, removes } = setup(
      { clusterId: 'cl-1', clusterName: 'prod', nodes: NODES },
      {
        planRemoveImpl: async () => {
          throw new ConnectError('quorum lost', Code.FailedPrecondition);
        },
      },
    );
    const fixture = TestBed.createComponent(RemoveNodesDialog);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    const boxes = el.querySelectorAll<HTMLInputElement>('input[type="checkbox"]');
    boxes[1].click();
    boxes[1].click();
    await settle(fixture);
    find<HTMLButtonElement>(el, '[data-testid="remove-plan"]').click();
    await settle(fixture);
    expect(removes).toHaveLength(0);

    boxes[1].click();
    await settle(fixture);
    find<HTMLButtonElement>(el, '[data-testid="remove-plan"]').click();
    await settle(fixture);
    expect(ref.close).not.toHaveBeenCalled();
    expect(find(el, '[data-testid="remove-error"]').textContent).toContain('quorum lost');

    buttonByText(el, 'Abbrechen').click();
    expect(ref.close).toHaveBeenCalledWith();
  });

  it('ignores duplicate submits while planRemove is in flight', async () => {
    let resolvePlan!: (res: { plan: ProvPlan }) => void;
    const { removes } = setup(
      { clusterId: 'cl-1', clusterName: 'prod', nodes: NODES },
      {
        planRemoveImpl: () =>
          new Promise((resolve) => {
            resolvePlan = resolve;
          }),
      },
    );
    const fixture = TestBed.createComponent(RemoveNodesDialog);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    el.querySelectorAll<HTMLInputElement>('input[type="checkbox"]')[1].click();
    await settle(fixture);
    const btn = find<HTMLButtonElement>(el, '[data-testid="remove-plan"]');
    btn.click();
    btn.click();
    await settle(fixture, 2);
    expect(removes).toHaveLength(1);
    resolvePlan({ plan: testPlan({ operation: 'remove', destructive: true }) });
    await settle(fixture);
  });
});

describe('UpgradeDialog', () => {
  it('shows a skeleton while distributions are loading', () => {
    setup(
      {
        clusterId: 'cl-1',
        clusterName: 'prod',
        distribution: 'k3s',
        currentVersion: 'v1.30.8+k3s1',
      },
      { getDistributions: () => new Promise(() => undefined) },
    );
    const fixture = TestBed.createComponent(UpgradeDialog);
    fixture.detectChanges();
    expect((fixture.nativeElement as HTMLElement).querySelector('z-skeleton')).not.toBeNull();
  });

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
    typeInto(find<HTMLInputElement>(el, '#k8s-upgrade-maxFailures'), '-1');
    typeInto(find<HTMLInputElement>(el, '#k8s-upgrade-pauseBetweenSeconds'), '9999');
    typeInto(find<HTMLInputElement>(el, '#k8s-upgrade-healthWaitSeconds'), 'abc');
    await settle(fixture);
    find<HTMLButtonElement>(el, '[data-testid="upgrade-plan"]').click();
    await settle(fixture);
    expect(upgrades.length).toBe(0);
    expect(el.textContent).toContain('Gib eine ganze Zahl von 1 bis');
    expect(el.textContent).toContain('Gib eine ganze Zahl von 0 bis');

    typeInto(find<HTMLInputElement>(el, '#k8s-upgrade-batchSize'), '2');
    typeInto(find<HTMLInputElement>(el, '#k8s-upgrade-maxFailures'), '1');
    typeInto(find<HTMLInputElement>(el, '#k8s-upgrade-pauseBetweenSeconds'), '30');
    typeInto(find<HTMLInputElement>(el, '#k8s-upgrade-healthWaitSeconds'), '120');
    typeInto(select, 'v1.30.10+k3s1');
    await settle(fixture);
    find<HTMLButtonElement>(el, '[data-testid="upgrade-plan"]').click();
    await settle(fixture);
    expect(upgrades[0]).toMatchObject({
      clusterId: 'cl-1',
      targetVersion: 'v1.30.10+k3s1',
      strategy: { batchSize: 2, maxFailures: 1, pauseBetweenSeconds: 30, healthWaitSeconds: 120 },
    });
    expect(ref.close).toHaveBeenCalled();
  });

  it('shows an error alert when planUpgrade fails and allows canceling', async () => {
    const { ref } = setup(
      {
        clusterId: 'cl-1',
        clusterName: 'prod',
        distribution: 'k3s',
        currentVersion: 'v1.30.8+k3s1',
      },
      {
        planUpgradeImpl: async () => {
          throw new ConnectError('upgrade blocked', Code.FailedPrecondition);
        },
      },
    );
    const fixture = TestBed.createComponent(UpgradeDialog);
    await settle(fixture, 6);
    const el = fixture.nativeElement as HTMLElement;
    find<HTMLButtonElement>(el, '[data-testid="upgrade-plan"]').click();
    await settle(fixture);
    expect(ref.close).not.toHaveBeenCalled();
    expect(find(el, '[data-testid="upgrade-error"]').textContent).toContain('upgrade blocked');

    buttonByText(el, 'Abbrechen').click();
    expect(ref.close).toHaveBeenCalledWith();
  });

  it('ignores duplicate submits while planUpgrade is in flight', async () => {
    let resolvePlan!: (res: { plan: ProvPlan }) => void;
    const { upgrades } = setup(
      {
        clusterId: 'cl-1',
        clusterName: 'prod',
        distribution: 'k3s',
        currentVersion: 'v1.30.8+k3s1',
      },
      {
        planUpgradeImpl: () =>
          new Promise((resolve) => {
            resolvePlan = resolve;
          }),
      },
    );
    const fixture = TestBed.createComponent(UpgradeDialog);
    await settle(fixture, 6);
    const btn = find<HTMLButtonElement>(fixture.nativeElement, '[data-testid="upgrade-plan"]');
    btn.click();
    btn.click();
    await settle(fixture, 2);
    expect(upgrades).toHaveLength(1);
    resolvePlan({ plan: testPlan({ operation: 'upgrade' }) });
    await settle(fixture);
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

  it('shows a danger error alert and allows retrying when getDistributions fails', async () => {
    let attempts = 0;
    setup(
      {
        clusterId: 'cl-1',
        clusterName: 'prod',
        distribution: 'k3s',
        currentVersion: 'v1.30.8+k3s1',
      },
      {
        getDistributions: async () => {
          attempts++;
          if (attempts === 1) {
            throw new ConnectError('panel down', Code.Unavailable);
          }
          return {
            distributions: [testDistribution({ versions: ['v1.31.4+k3s1', 'v1.30.8+k3s1'] })],
          };
        },
      },
    );
    const fixture = TestBed.createComponent(UpgradeDialog);
    await settle(fixture, 6);
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('[data-testid="upgrade-no-target"]')).toBeNull();
    const errorAlert = find(el, '[data-testid="upgrade-error"]');
    expect(errorAlert.textContent).toContain(TEXTE.k8sProvisioning.assistent.ladeFehler);
    expect(errorAlert.textContent).toContain(TEXTE.fehler.nichtVerfuegbar);

    buttonByText(el, TEXTE.k8sProvisioning.assistent.erneutLaden).click();
    await settle(fixture, 6);
    expect(attempts).toBe(2);
    expect(el.querySelector('[data-testid="upgrade-error"]')).toBeNull();
    expect(el.querySelector('#k8s-upgrade-target')).not.toBeNull();
  });
});
