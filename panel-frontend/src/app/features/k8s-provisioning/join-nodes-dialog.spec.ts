import { create } from '@bufbuild/protobuf';
import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError } from '@connectrpc/connect';
import { InventorySchema } from '../../../gen/zenitdeck/agent/v1/agent_pb';
import { ServerSchema, ServerStatus, type Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import { ServerApi } from '../../core/api/server-api';
import { TEXTE } from '../../i18n/texte';
import { JoinNodesDialog, type JoinNodesData } from './join-nodes-dialog';
import { ProvisioningApi, type PlanWithReport } from './provisioning-api';
import { buttonByText, find, settle } from './spec-helpers';
import { testCheck, testPlan, testReport } from './testing';

function makeServer(id: string, name: string): Server {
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

interface Options {
  memberIds?: string[];
  servers?: Server[];
  listServersImpl?: () => Promise<Server[]>;
  planJoinImpl?: (
    clusterId: string,
    members: readonly { serverId: string; role: string }[],
  ) => Promise<PlanWithReport>;
}

async function setup(options: Options = {}) {
  const ref = { close: vi.fn() };
  const serverApi = {
    listServers: vi.fn(
      options.listServersImpl ??
        (async () => options.servers ?? [makeServer('srv-1', 'cp-1'), makeServer('srv-2', 'w-1')]),
    ),
  };
  const api = {
    planJoin: vi.fn(
      options.planJoinImpl ??
        (async () => ({
          plan: testPlan({ operation: 'join', runId: 'run-j' }),
          report: testReport([testCheck({ serverId: 'srv-2' })]),
        })),
    ),
  };
  const data: JoinNodesData = {
    clusterId: 'cl-1',
    clusterName: 'prod',
    memberIds: options.memberIds ?? ['srv-1'],
  };
  TestBed.configureTestingModule({
    providers: [
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: data },
      { provide: ServerApi, useValue: serverApi },
      { provide: ProvisioningApi, useValue: api },
    ],
  });
  const fixture = TestBed.createComponent(JoinNodesDialog);
  const el = fixture.nativeElement as HTMLElement;
  return { fixture, el, ref, api, serverApi };
}

describe('JoinNodesDialog', () => {
  it('shows skeletons while loading servers', async () => {
    let resolveServers!: (servers: Server[]) => void;
    const { fixture, el } = await setup({
      listServersImpl: () =>
        new Promise((resolve) => {
          resolveServers = resolve;
        }),
    });
    fixture.detectChanges();
    expect(el.querySelectorAll('z-skeleton').length).toBeGreaterThan(0);
    resolveServers([makeServer('srv-2', 'w-1')]);
    await settle(fixture);
    expect(el.querySelector('[data-testid="server-picker"]')).not.toBeNull();
  });

  it('excludes existing members and shows empty state when no candidates remain', async () => {
    const { fixture, el } = await setup({
      servers: [makeServer('srv-1', 'cp-1')],
      memberIds: ['srv-1'],
    });
    await settle(fixture);
    expect(el.querySelector('[data-testid="server-picker"]')).toBeNull();
    expect(el.textContent).toContain('Keine Server verfügbar');
  });

  it('validates that at least one server is selected before calling planJoin', async () => {
    const { fixture, el, api } = await setup();
    await settle(fixture);
    find<HTMLButtonElement>(el, '[data-testid="join-plan"]').click();
    await settle(fixture);
    expect(el.textContent).toContain('Wähle mindestens einen Server aus.');
    expect(api.planJoin).not.toHaveBeenCalled();
  });

  it('keeps the dialog open and shows blocking preflight checks', async () => {
    const { fixture, el, ref, api } = await setup({
      planJoinImpl: async () => ({
        plan: testPlan({ operation: 'join' }),
        report: testReport([
          testCheck({ name: 'agent_online', serverId: 'srv-2', ok: false, message: 'offline' }),
        ]),
      }),
    });
    await settle(fixture);
    find<HTMLInputElement>(el, '[data-testid="server-row"] input[type="checkbox"]').click();
    await settle(fixture);
    find<HTMLButtonElement>(el, '[data-testid="join-plan"]').click();
    await settle(fixture);
    expect(api.planJoin).toHaveBeenCalledWith('cl-1', [
      { serverId: 'srv-2', role: 'control-plane' },
    ]);
    expect(ref.close).not.toHaveBeenCalled();
    expect(find(el, '[data-testid="preflight-blocked"]').textContent).toContain(
      '1 Prüfung blockiert',
    );
    expect(find(el, '[data-testid="preflight-server-srv-2"]').textContent).toContain('offline');
  });

  it('closes with the join plan, report, and server names when valid', async () => {
    const { fixture, el, ref } = await setup();
    await settle(fixture);
    const rows = el.querySelectorAll('[data-testid="server-row"]');
    expect(rows.length).toBe(1);
    find<HTMLInputElement>(rows[0], 'input[type="checkbox"]').click();
    await settle(fixture);
    find<HTMLButtonElement>(el, '[data-testid="join-plan"]').click();
    await settle(fixture);
    expect(ref.close).toHaveBeenCalledWith(
      expect.objectContaining({
        plan: expect.objectContaining({ runId: 'run-j', operation: 'join' }),
        serverNames: new Map([['srv-2', 'w-1']]),
      }),
    );
  });

  it('shows a panel error and stays open when planJoin fails', async () => {
    const { fixture, el, ref } = await setup({
      planJoinImpl: async () => {
        throw new ConnectError('cluster is busy', Code.AlreadyExists);
      },
    });
    await settle(fixture);
    find<HTMLInputElement>(el, '[data-testid="server-row"] input[type="checkbox"]').click();
    await settle(fixture);
    find<HTMLButtonElement>(el, '[data-testid="join-plan"]').click();
    await settle(fixture);
    expect(ref.close).not.toHaveBeenCalled();
    expect(find(el, '[data-testid="join-error"]').textContent).toContain('cluster is busy');
  });

  it('closes without calling planJoin when canceled and guards double submit', async () => {
    let resolvePlan!: (res: PlanWithReport) => void;
    const { fixture, el, ref, api } = await setup({
      planJoinImpl: () =>
        new Promise((resolve) => {
          resolvePlan = resolve;
        }),
    });
    await settle(fixture);
    buttonByText(el, 'Abbrechen').click();
    expect(ref.close).toHaveBeenCalledWith();
    expect(api.planJoin).not.toHaveBeenCalled();

    find<HTMLInputElement>(el, '[data-testid="server-row"] input[type="checkbox"]').click();
    await settle(fixture);
    const btn = find<HTMLButtonElement>(el, '[data-testid="join-plan"]');
    btn.click();
    btn.click();
    await settle(fixture, 2);
    expect(api.planJoin).toHaveBeenCalledTimes(1);
    resolvePlan({ plan: testPlan({ operation: 'join' }) });
    await settle(fixture);
  });

  it('shows a danger error alert and allows retrying when listServers fails', async () => {
    let attempts = 0;
    const { fixture, el } = await setup({
      listServersImpl: async () => {
        attempts++;
        if (attempts === 1) {
          throw new ConnectError('down', Code.Unavailable);
        }
        return [makeServer('srv-2', 'w-1')];
      },
    });
    await settle(fixture);
    expect(el.textContent).not.toContain('Keine Server verfügbar');
    const errorAlert = find(el, '[data-testid="join-servers-error"]');
    expect(errorAlert.textContent).toContain(TEXTE.fehler.nichtVerfuegbar);

    buttonByText(el, TEXTE.k8sProvisioning.assistent.erneutLaden).click();
    await settle(fixture, 6);
    expect(attempts).toBe(2);
    expect(el.querySelector('[data-testid="join-servers-error"]')).toBeNull();
    expect(el.querySelector('[data-testid="server-picker"]')).not.toBeNull();
  });
});
