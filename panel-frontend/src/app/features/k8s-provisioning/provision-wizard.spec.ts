import { create } from '@bufbuild/protobuf';
import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { InventorySchema } from '../../../gen/zenitdeck/agent/v1/agent_pb';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  ProvisioningService,
  ProvNodeRole,
  ProvRunStatus,
  type ProvPlanCreateClusterRequest,
  type ProvPreflightClusterRequest,
} from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { ServerSchema, ServerService, ServerStatus } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import {
  ProvisionWizard,
  clusterNameError,
  defaultVersion,
  wantsS3,
  wizardState,
} from './provision-wizard';
import { buttonByText, find, settle, typeInto } from './spec-helpers';
import { testCheck, testDistribution, testPlan, testReport, testRke2, testRun } from './testing';

describe('provision wizard helpers', () => {
  it.each([
    { name: '', error: 'Gib dem Cluster einen Namen.' },
    { name: 'prod-1', error: '' },
    { name: 'Prod', error: expect.stringContaining('Kleinbuchstaben') },
    { name: 'prod-', error: expect.stringContaining('Kleinbuchstaben') },
    { name: 'a'.repeat(64), error: expect.stringContaining('63') },
  ])('clusterNameError($name)', ({ name, error }) => {
    expect(clusterNameError(name)).toEqual(error);
  });

  it('computes step states', () => {
    expect([1, 2, 3, 4].map((s) => wizardState(s as 1, 2))).toEqual([
      'done',
      'current',
      'locked',
      'locked',
    ]);
  });

  it('preselects the default version or the newest', () => {
    expect(defaultVersion(testDistribution())).toBe('v1.31.4+k3s1');
    expect(defaultVersion(testDistribution({ defaultVersion: 'v9' }))).toBe('v1.31.4+k3s1');
    expect(defaultVersion(testRke2())).toBe('');
    expect(defaultVersion(undefined)).toBe('');
  });

  it('detects the S3 target', () => {
    expect(wantsS3({ etcd_snapshots: { s3: { bucket: 'b' } } })).toBe(true);
    expect(wantsS3({ etcd_snapshots: { disabled: false } })).toBe(false);
    expect(wantsS3({})).toBe(false);
  });
});

interface Options {
  role?: Role;
  blocking?: boolean;
  planError?: ConnectError;
}

function server(id: string, name: string) {
  return create(ServerSchema, {
    id,
    name,
    status: ServerStatus.ONLINE,
    inventory: create(InventorySchema, {
      osName: 'Ubuntu',
      osVersion: '24.04',
      arch: 'amd64',
      cpuCount: 4,
    }),
  });
}

async function setup(options: Options = {}) {
  const preflights: ProvPreflightClusterRequest[] = [];
  const plans: ProvPlanCreateClusterRequest[] = [];
  const creates: string[] = [];
  const transport = createRouterTransport((router) => {
    router.service(ServerService, {
      listServers: () => ({ servers: [server('srv-1', 'cp-1'), server('srv-2', 'w-1')] }),
    });
    router.service(ProvisioningService, {
      getDistributions: () => ({ distributions: [testDistribution(), testRke2()] }),
      preflightCluster: (req) => {
        preflights.push(req);
        return {
          report: testReport([
            testCheck({ name: 'control_plane_count' }),
            testCheck({
              name: 'agent_online',
              serverId: 'srv-2',
              ok: !options.blocking,
              message: 'agent offline',
            }),
            testCheck({
              name: 'resources',
              serverId: 'srv-1',
              ok: false,
              blocking: false,
              message: '2 CPU',
            }),
          ]),
        };
      },
      planCreateCluster: (req) => {
        plans.push(req);
        if (options.planError) {
          throw options.planError;
        }
        return { plan: testPlan({ warnings: ['srv-1 has little memory'] }) };
      },
      createCluster: (req) => {
        creates.push(req.runId);
        return { run: testRun({ status: ProvRunStatus.QUEUED }) };
      },
      getProvisioningRun: () => ({ run: testRun({ status: ProvRunStatus.SUCCEEDED }) }),
    });
  });
  const dialog = { confirm: vi.fn(() => of(true)), open: vi.fn() };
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
  const fixture = TestBed.createComponent(ProvisionWizard);
  await settle(fixture, 6);
  const el = fixture.nativeElement as HTMLElement;
  const click = async (text: string) => {
    buttonByText(el, text).click();
    await settle(fixture, 6);
  };
  return { fixture, el, click, preflights, plans, creates, dialog };
}

async function toReview(s: Awaited<ReturnType<typeof setup>>): Promise<void> {
  typeInto(find<HTMLInputElement>(s.el, '#k8s-wiz-name'), 'prod');
  await s.click('Weiter');
  const boxes = s.el.querySelectorAll<HTMLInputElement>(
    '[data-testid="server-row"] input[type="checkbox"]',
  );
  boxes[0].click();
  boxes[1].click();
  await settle(s.fixture);
  await s.click('Weiter');
  await s.click('Prüfen und planen');
}

describe('ProvisionWizard', () => {
  it('tells non-admins that only admins can create clusters', async () => {
    const { el } = await setup({ role: Role.OPERATOR });
    expect(el.querySelector('[data-testid="wizard-admin-only"]')).not.toBeNull();
    expect(el.querySelector('[data-testid="provision-wizard"]')).toBeNull();
  });

  it('validates the name before going on', async () => {
    const { el, click } = await setup();
    await click('Weiter');
    expect(el.textContent).toContain('Gib dem Cluster einen Namen.');
    expect(el.querySelector('[data-testid="server-picker"]')).toBeNull();
  });

  it('marks disabled distributions and preselects k3s with its default version', async () => {
    const { el } = await setup();
    expect(el.textContent).toContain('keine Version freigegeben');
    expect(find<HTMLSelectElement>(el, '#k8s-wiz-version').value).toBe('v1.31.4+k3s1');
  });

  it('needs a control-plane server', async () => {
    const s = await setup();
    typeInto(find<HTMLInputElement>(s.el, '#k8s-wiz-name'), 'prod');
    await s.click('Weiter');
    await s.click('Weiter');
    expect(find(s.el, '[data-testid="selection-error"]').textContent).toContain(
      'mindestens einen Server',
    );
  });

  it('runs preflight and plan, shows both and starts the run', async () => {
    const s = await setup();
    await toReview(s);

    expect(s.preflights.length).toBe(1);
    expect(s.preflights[0].members.map((m) => [m.serverId, m.role])).toEqual([
      ['srv-1', ProvNodeRole.CONTROL_PLANE],
      ['srv-2', ProvNodeRole.WORKER],
    ]);
    const cfg = JSON.parse(s.preflights[0].configJson);
    expect(cfg).toMatchObject({
      version: 'v1.31.4+k3s1',
      cni: 'flannel',
      cluster_cidr: '10.42.0.0/16',
    });

    expect(s.plans[0]).toMatchObject({ name: 'prod', distribution: 'k3s' });
    expect(s.plans[0].s3Credentials).toBeUndefined();
    expect(find(s.el, '[data-testid="preflight-ok"]').textContent).toContain('1 Warnung');
    expect(find(s.el, '[data-testid="plan-warnings"]').textContent).toContain('little memory');
    expect(s.el.querySelectorAll('[data-testid^="plan-batch-"]').length).toBe(3);

    find<HTMLButtonElement>(s.el, '[data-testid="wizard-confirm"]').click();
    await settle(s.fixture, 8);
    expect(s.dialog.confirm).toHaveBeenCalled();
    expect(s.creates).toEqual(['run-1']);
    expect(s.el.querySelector('[data-testid="run-progress"]')).not.toBeNull();
    expect(find(s.el, '[data-testid="run-status"]').textContent).toContain('Erfolgreich');
  });

  it('stops at blocking preflight checks', async () => {
    const s = await setup({ blocking: true });
    await toReview(s);
    expect(find(s.el, '[data-testid="preflight-blocked"]').textContent).toContain(
      '1 Prüfung blockiert',
    );
    expect(find(s.el, '[data-testid="preflight-server-srv-2"]').textContent).toContain(
      'agent offline',
    );
    expect(s.plans.length).toBe(0);
    expect(s.el.querySelector('[data-testid="wizard-confirm"]')).toBeNull();
    expect(s.el.querySelector('[data-testid="wizard-recheck"]')).not.toBeNull();
  });

  it('shows a plan error', async () => {
    const s = await setup({
      planError: new ConnectError('k3s is not enabled', Code.FailedPrecondition),
    });
    await toReview(s);
    expect(find(s.el, '[data-testid="plan-error"]').textContent).toContain('k3s is not enabled');
  });

  it('asks for S3 credentials when the S3 target is switched on', async () => {
    const s = await setup();
    typeInto(find<HTMLInputElement>(s.el, '#k8s-wiz-name'), 'prod');
    await s.click('Weiter');
    s.el
      .querySelectorAll<HTMLInputElement>('[data-testid="server-row"] input[type="checkbox"]')[0]
      .click();
    await settle(s.fixture);
    await s.click('Weiter');
    const s3Group = find(s.el, '[data-testid="group-etcd_snapshots.s3"]');
    s3Group.querySelector<HTMLInputElement>('input[type="checkbox"]')!.click();
    await settle(s.fixture);
    expect(s.el.querySelector('[data-testid="s3-credentials"]')).not.toBeNull();
    await s.click('Prüfen und planen');
    expect(s.el.textContent).toContain('Gib einen Wert ein.');
    expect(s.el.textContent).toContain('Gib Access Key und Secret Key');
    expect(s.preflights.length).toBe(0);
  });
});
