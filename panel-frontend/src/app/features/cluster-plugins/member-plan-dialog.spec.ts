import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { Subject, of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import {
  ClusterPluginService,
  PluginMemberOperation,
  type PluginPlan,
} from '../../../gen/zenitdeck/api/v1/clusterplugins_pb';
import { ServerService, ServerStatus } from '../../../gen/zenitdeck/api/v1/server_pb';
import { JobState, UpdateService } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { buttonByText, label, settle, typeInto } from '../clusters/spec-helpers';
import { testJob } from '../updates/testing';
import { MemberPlanDialog, type MemberPlanData } from './member-plan-dialog';
import { pveJoinPlan, pveRemovePlan } from './testing';
import { TEXTE } from '../../i18n/texte';

const P = TEXTE.clusterPlugins.plan;

const SERVERS = [
  { id: 'srv-1', name: 'node-01', status: ServerStatus.ONLINE },
  { id: 'srv-5', name: 'node-05', status: ServerStatus.OFFLINE },
  { id: 'srv-4', name: 'node-04', status: ServerStatus.ONLINE },
];

const MEMBERS = [
  { serverId: 'srv-1', serverName: 'node-01' },
  { serverId: 'srv-3', serverName: 'node-03' },
];

interface Options {
  plan?: PluginPlan;
  planFail?: ConnectError;
  executeFail?: ConnectError;
}

interface Call {
  clusterId: string;
  operation: PluginMemberOperation;
  members: { serverId: string; roles: string[] }[];
  confirmName?: string;
  pveRootPassword?: string;
}

async function setup(data: Partial<MemberPlanData> = {}, options: Options = {}) {
  const plans: Call[] = [];
  const executions: Call[] = [];
  const members = (ms: { serverId: string; roles: string[] }[]) =>
    ms.map((m) => ({ serverId: m.serverId, roles: [...m.roles] }));
  const transport = createRouterTransport((router) => {
    router.service(ServerService, { listServers: () => ({ servers: SERVERS }) });
    router.service(ClusterPluginService, {
      planMembers: (req) => {
        plans.push({ clusterId: req.clusterId, operation: req.operation, members: members(req.members) });
        if (options.planFail) {
          throw options.planFail;
        }
        return { plan: options.plan ?? pveJoinPlan() };
      },
      executePlan: (req) => {
        executions.push({
          clusterId: req.clusterId,
          operation: req.operation,
          members: members(req.members),
          confirmName: req.confirmName,
          pveRootPassword: req.pveRootPassword,
        });
        if (options.executeFail) {
          throw options.executeFail;
        }
        return { jobId: 'job-7', plan: options.plan ?? pveJoinPlan(), auditId: 'a-1' };
      },
    });
    router.service(UpdateService, {
      getJob: (req) => ({
        job: testJob({ id: req.jobId, kind: 'clusterplugins.plan', state: JobState.RUNNING }),
      }),
      async *watchJob(_req, ctx) {
        await new Promise((resolve) => ctx.signal.addEventListener('abort', resolve));
        yield* [];
      },
    });
  });
  const ref = {
    close: vi.fn(),
    disableClose: false,
    keydownEvents: new Subject<KeyboardEvent>(),
    backdropClick: new Subject<MouseEvent>(),
  };
  const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() };
  const stepUp = { run: vi.fn(<R>(fn: () => Promise<R>) => fn()) };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      {
        provide: DIALOG_DATA,
        useValue: {
          clusterId: 'c1',
          clusterName: 'pve-prod',
          operation: 'join',
          members: MEMBERS,
          isAdmin: false,
          ...data,
        } satisfies MemberPlanData,
      },
      { provide: DialogRef, useValue: ref },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: { confirm: vi.fn(() => of(true)) } },
      { provide: StepUp, useValue: stepUp },
    ],
  });
  const fixture = TestBed.createComponent(MemberPlanDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const candidates = () => [...el.querySelectorAll('[data-testid="plan-candidate"]')].map(label);
  const check = async (name: string) => {
    const row = [...el.querySelectorAll('[data-testid="plan-candidate"]')].find((r) => label(r).includes(name))!;
    row.querySelector<HTMLInputElement>('input[type="checkbox"]')!.click();
    await settle(fixture);
  };
  const fill = async (selector: string, value: string) => {
    typeInto(el.querySelector<HTMLInputElement>(selector)!, value);
    await settle(fixture);
  };
  const submitForm = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture, 8);
  };
  const testId = (id: string) => el.querySelector<HTMLElement>(`[data-testid="${id}"]`);
  return { fixture, el, ref, toast, stepUp, plans, executions, candidates, check, fill, submitForm, testId };
}

describe('MemberPlanDialog', () => {
  it('join offers the servers that are not yet members, sorted by name', async () => {
    const { candidates } = await setup();
    const rows = candidates();
    expect(rows).toHaveLength(2);
    expect(rows[0]).toContain('node-04');
    expect(rows[1]).toContain('node-05');
  });

  it('needs a selection before it plans', async () => {
    const { el, plans, submitForm } = await setup();
    await submitForm();
    expect(el.textContent).toContain(P.keineAuswahl);
    expect(plans).toHaveLength(0);
  });

  it('rejects invalid roles', async () => {
    const { el, plans, check, fill, submitForm } = await setup();
    await check('node-04');
    await fill('input[id$="-roles"]', 'bad role!');
    await submitForm();
    expect(el.textContent).toContain(TEXTE.cluster.rolleUngueltig('role!'));
    expect(plans).toHaveLength(0);
  });

  it('plans a join, shows the plan and runs it with the root password', async () => {
    const { el, plans, executions, check, fill, submitForm, testId, toast, ref, stepUp } = await setup();
    await check('node-04');
    await fill('input[id$="-roles"]', 'node');
    await submitForm();
    expect(plans).toEqual([
      { clusterId: 'c1', operation: PluginMemberOperation.JOIN, members: [{ serverId: 'srv-4', roles: ['node'] }] },
    ]);
    expect(testId('plan-summary')?.textContent).toContain('join 1 node(s)');
    expect(testId('plan-warnings')?.textContent).toContain('pvecm add refuses');
    expect(testId('plan-destructive')).toBeNull();
    const steps = [...el.querySelectorAll('[data-testid="plan-step"]')].map(label);
    expect(steps).toHaveLength(4);
    expect(steps[1]).toContain(P.stufe(2));
    expect(steps[1]).toContain('join-node-04');
    expect(steps[1]).toContain(P.geheimnis);
    expect(steps[1]).toContain('node-04');
    expect(el.querySelector('[id$="-confirm"]')).toBeNull();

    await submitForm();
    expect(el.textContent).toContain(P.passwortFehlt);
    expect(executions).toHaveLength(0);

    await fill('input[type="password"]', 's3cret');
    await submitForm();
    expect(stepUp.run).toHaveBeenCalled();
    expect(executions).toEqual([
      {
        clusterId: 'c1',
        operation: PluginMemberOperation.JOIN,
        members: [{ serverId: 'srv-4', roles: ['node'] }],
        confirmName: '',
        pveRootPassword: 's3cret',
      },
    ]);
    expect(toast.success).toHaveBeenCalledWith(P.gestartet);
    expect(testId('job-progress')).not.toBeNull();
    expect(el.querySelector('input[type="password"]')).toBeNull();
    buttonByText(el, P.fertig).click();
    expect(ref.close).toHaveBeenCalledWith({ jobId: 'job-7', state: undefined });
  });

  it('back returns to the selection and keeps it', async () => {
    const { el, fixture, check, submitForm, testId, candidates } = await setup();
    await check('node-04');
    await submitForm();
    expect(testId('plan-view')).not.toBeNull();
    buttonByText(el, P.zurueck).click();
    await settle(fixture);
    expect(testId('plan-view')).toBeNull();
    expect(candidates()).toHaveLength(2);
    expect(el.textContent).toContain(P.ausgewaehlt(1));
  });

  it('shows a plan refusal and stays in the selection', async () => {
    const { el, check, submitForm, testId } = await setup(
      {},
      { planFail: new ConnectError('plan: node-04 has running guests', Code.FailedPrecondition) },
    );
    await check('node-04');
    await submitForm();
    expect(testId('plan-error')?.textContent).toContain('running guests');
    expect(testId('plan-error')?.textContent).toContain(P.fehlerPlan);
    expect(testId('plan-view')).toBeNull();
    expect(el.querySelectorAll('[data-testid="plan-candidate"]')).toHaveLength(2);
  });

  it('remove offers the members; a destructive plan is blocked for operators', async () => {
    const { candidates, check, submitForm, testId, executions } = await setup(
      { operation: 'remove' },
      { plan: pveRemovePlan() },
    );
    expect(candidates().map((c) => c.trim())).toEqual(['node-01', 'node-03']);
    await check('node-03');
    await submitForm();
    expect(testId('plan-destructive')).not.toBeNull();
    expect(testId('plan-admin-only')).not.toBeNull();
    expect((testId('plan-execute') as HTMLButtonElement).disabled).toBe(true);
    await submitForm();
    expect(executions).toHaveLength(0);
  });

  it('a destructive plan needs the cluster name and goes through StepUp', async () => {
    const { el, check, fill, submitForm, executions, stepUp, plans } = await setup(
      { operation: 'remove', isAdmin: true },
      { plan: pveRemovePlan() },
    );
    await check('node-03');
    await submitForm();
    expect(plans[0]).toMatchObject({ operation: PluginMemberOperation.REMOVE, members: [{ serverId: 'srv-3', roles: [] }] });
    await submitForm();
    expect(el.textContent).toContain(P.nameFehlt);
    await fill('input[id$="-confirm"]', 'pve-pro');
    await submitForm();
    expect(el.textContent).toContain(P.nameFalsch);
    expect(stepUp.run).not.toHaveBeenCalled();
    await fill('input[id$="-confirm"]', ' pve-prod ');
    await submitForm();
    expect(stepUp.run).toHaveBeenCalled();
    expect(executions).toEqual([
      {
        clusterId: 'c1',
        operation: PluginMemberOperation.REMOVE,
        members: [{ serverId: 'srv-3', roles: [] }],
        confirmName: 'pve-prod',
        pveRootPassword: '',
      },
    ]);
  });

  it('stays on the plan when the second factor is canceled', async () => {
    const { check, fill, submitForm, executions, stepUp, testId } = await setup(
      { operation: 'remove', isAdmin: true },
      { plan: pveRemovePlan() },
    );
    stepUp.run.mockImplementation(() => Promise.reject(new StepUpCanceledError()));
    await check('node-03');
    await submitForm();
    await fill('input[id$="-confirm"]', 'pve-prod');
    await submitForm();
    expect(executions).toHaveLength(0);
    expect(testId('plan-error')).toBeNull();
    expect(testId('plan-view')).not.toBeNull();
    expect(testId('job-progress')).toBeNull();
  });

  it('shows an execute refusal on the plan', async () => {
    const { check, fill, submitForm, testId } = await setup(
      {},
      { executeFail: new ConnectError('a plan is already queued or running for this cluster', Code.FailedPrecondition) },
    );
    await check('node-04');
    await submitForm();
    await fill('input[type="password"]', 'pw');
    await submitForm();
    expect(testId('plan-error')?.textContent).toContain('already queued');
    expect(testId('plan-error')?.textContent).toContain(P.fehlerAusfuehren);
    expect(testId('job-progress')).toBeNull();
  });

  it('Escape after the start closes with the job, not while ExecutePlan runs', async () => {
    const { fixture, check, fill, submitForm, ref, stepUp } = await setup();
    expect(ref.disableClose).toBe(true);
    await check('node-04');
    await submitForm();
    await fill('input[type="password"]', 'pw');
    let release!: () => void;
    const run = stepUp.run.getMockImplementation()!;
    stepUp.run.mockImplementation(async (fn) => {
      await new Promise<void>((resolve) => (release = resolve));
      return run(fn);
    });
    await submitForm();
    ref.keydownEvents.next(new KeyboardEvent('keydown', { key: 'Escape' }));
    ref.backdropClick.next(new MouseEvent('click'));
    expect(ref.close).not.toHaveBeenCalled();
    release();
    await settle(fixture, 8);
    ref.keydownEvents.next(new KeyboardEvent('keydown', { key: 'Escape' }));
    expect(ref.close).toHaveBeenCalledWith({ jobId: 'job-7', state: undefined });
  });

  it('the backdrop in the selection dismisses without a result', async () => {
    const { ref } = await setup();
    ref.backdropClick.next(new MouseEvent('click'));
    expect(ref.close).toHaveBeenCalledWith(undefined);
  });
});
