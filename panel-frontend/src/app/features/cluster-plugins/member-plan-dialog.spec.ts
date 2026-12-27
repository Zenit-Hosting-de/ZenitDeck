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
import { ClusterPluginsApi } from './cluster-plugins-api';
import { MemberPlanDialog, type MemberPlanData } from './member-plan-dialog';
import { pveJoinPlan, pveRemovePlan } from './testing';
import { TEXTE } from '../../i18n/texte';

const P = TEXTE.clusterPlugins.plan;

const SERVERS: { id: string; name: string; status: ServerStatus; labels?: Record<string, string> }[] = [
  { id: 'srv-1', name: 'node-01', status: ServerStatus.ONLINE, labels: { env: 'prod' } },
  { id: 'srv-5', name: 'node-05', status: ServerStatus.OFFLINE, labels: { env: 'dev' } },
  { id: 'srv-4', name: 'node-04', status: ServerStatus.ONLINE, labels: { env: 'prod', rack: 'r2' } },
  { id: 'srv-6', name: 'edge-06', status: ServerStatus.ONLINE },
];

const MEMBERS = [
  { serverId: 'srv-1', serverName: 'node-01' },
  { serverId: 'srv-3', serverName: 'node-03' },
];

interface Options {
  plan?: PluginPlan;
  /** Answers of PlanMembers in order (the last one repeats); wins over `plan`. */
  planSequence?: PluginPlan[];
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
        const seq = options.planSequence;
        if (seq) {
          return { plan: seq[Math.min(plans.length - 1, seq.length - 1)] };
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
  const filter = async (value: string) => {
    typeInto(testId('plan-filter') as HTMLInputElement, value);
    await settle(fixture);
  };
  return { fixture, el, ref, toast, stepUp, plans, executions, candidates, check, fill, submitForm, testId, filter };
}

describe('MemberPlanDialog', () => {
  it('join offers the servers that are not yet members, sorted by name', async () => {
    const { candidates } = await setup();
    const rows = candidates();
    expect(rows).toHaveLength(3);
    expect(rows[0]).toContain('edge-06');
    expect(rows[1]).toContain('node-04');
    expect(rows[1]).toContain('env=prod rack=r2');
    expect(rows[2]).toContain('node-05');
  });

  it('filters the join candidates by name and label and keeps hidden selections', async () => {
    const { el, fixture, candidates, check, filter, testId, submitForm, plans } = await setup();
    await check('node-05');
    await filter('env=prod');
    expect(candidates().map((c) => c.trim().split(/\s+/)[0])).toEqual(['node-04']);
    expect(testId('plan-filter-count')?.textContent).toContain(P.filterAngezeigt(1, 3));
    expect(testId('plan-hidden-selected')?.textContent).toContain(P.filterAusgeblendet(1));

    // "Select all" acts on the visible candidates only.
    el.querySelector<HTMLInputElement>('.picker > z-checkbox input[type="checkbox"]')!.click();
    await settle(fixture);
    expect(el.textContent).toContain(P.ausgewaehlt(2));

    await filter('nothing');
    expect(candidates()).toHaveLength(0);
    expect(testId('plan-no-match')?.textContent).toContain(P.filterKeineTreffer);
    expect(testId('plan-hidden-selected')?.textContent).toContain(P.filterAusgeblendet(2));

    await filter('');
    expect(candidates()).toHaveLength(3);
    expect(testId('plan-filter-count')).toBeNull();
    await submitForm();
    expect(plans[0].members.map((m) => m.serverId)).toEqual(['srv-4', 'srv-5']);
  });

  it('Enter in the filter does not create a plan', async () => {
    const { testId, plans, fixture } = await setup();
    const input = testId('plan-filter') as HTMLInputElement;
    const ev = new KeyboardEvent('keydown', { key: 'Enter', cancelable: true, bubbles: true });
    input.dispatchEvent(ev);
    await settle(fixture);
    expect(ev.defaultPrevented).toBe(true);
    expect(plans).toHaveLength(0);
  });

  it('remove has no filter', async () => {
    const { testId } = await setup({ operation: 'remove' }, { plan: pveRemovePlan() });
    expect(testId('plan-filter')).toBeNull();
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
    expect(testId('plan-stale')).toBeNull();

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
    expect(candidates()).toHaveLength(3);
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
    expect(el.querySelectorAll('[data-testid="plan-candidate"]')).toHaveLength(3);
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
    expect(testId('plan-stale')).toBeNull();
    expect(testId('plan-replan')).toBeNull();
    expect(testId('job-progress')).toBeNull();
  });

  it('a plan that became destructive offers a new plan instead of the raw error', async () => {
    const { el, fixture, check, fill, submitForm, testId, plans, executions, toast } = await setup(
      { operation: 'remove', isAdmin: true },
      {
        planSequence: [pveRemovePlan({ destructive: false }), pveRemovePlan()],
        executeFail: new ConnectError('destructive plan: confirm_name must be the cluster name', Code.FailedPrecondition),
      },
    );
    await check('node-03');
    await submitForm();
    expect(testId('plan-destructive')).toBeNull();
    await submitForm();
    expect(executions).toHaveLength(1);
    expect(executions[0].confirmName).toBe('');
    expect(testId('plan-error')).toBeNull();
    const stale = testId('plan-stale')!;
    expect(stale.textContent).toContain(P.veraltetTitel);
    expect(stale.textContent).toContain(P.veraltet.destructive);
    expect(testId('plan-view')).not.toBeNull();
    // The outdated plan cannot be sent again; only a new plan can run.
    expect((testId('plan-execute') as HTMLButtonElement).disabled).toBe(true);
    await submitForm();
    expect(executions).toHaveLength(1);

    testId('plan-replan')!.click();
    await settle(fixture, 8);
    expect(plans).toHaveLength(2);
    expect(plans[1]).toEqual(plans[0]);
    expect(testId('plan-stale')).toBeNull();
    expect(testId('plan-destructive')).not.toBeNull();
    expect((testId('plan-execute') as HTMLButtonElement).disabled).toBe(false);
    expect(toast.info).toHaveBeenCalledWith(P.neuGeplant);
    // The new plan asks for the name, without an error before the next submit.
    const confirm = el.querySelector<HTMLInputElement>('input[id$="-confirm"]')!;
    expect(confirm.value).toBe('');
    expect(el.textContent).not.toContain(P.nameFehlt);
    await fill('input[id$="-confirm"]', 'pve-prod');
    await submitForm();
    expect(executions[1].confirmName).toBe('pve-prod');
  });

  it('a plan that now needs the root password offers a new plan', async () => {
    const { check, submitForm, testId } = await setup(
      {},
      {
        plan: pveJoinPlan({ steps: [{ name: 'wait', batch: 1, kind: 'wait' }] }),
        executeFail: new ConnectError('the plan needs pve_root_password', Code.InvalidArgument),
      },
    );
    await check('node-04');
    await submitForm();
    await submitForm();
    expect(testId('plan-stale')?.textContent).toContain(P.veraltet.secret);
  });

  it('a refused new plan returns to the selection with the error', async () => {
    const { fixture, check, fill, submitForm, testId, candidates } = await setup(
      {},
      {
        executeFail: new ConnectError('plan: node-04 has running guests', Code.FailedPrecondition),
      },
    );
    await check('node-04');
    await submitForm();
    await fill('input[type="password"]', 'pw');
    await submitForm();
    expect(testId('plan-stale')?.textContent).toContain(P.veraltet.changed);
    expect(testId('plan-stale')?.textContent).toContain('running guests');
    expect(fixture.nativeElement.querySelector('input[type="password"]').value).toBe('pw');

    // The panel now refuses the plan itself.
    const api = TestBed.inject(ClusterPluginsApi);
    vi.spyOn(api, 'planMembers').mockRejectedValueOnce(
      new ConnectError('plan: node-04 has running guests', Code.FailedPrecondition),
    );
    testId('plan-replan')!.click();
    await settle(fixture, 8);
    expect(testId('plan-view')).toBeNull();
    expect(testId('plan-error')?.textContent).toContain(P.fehlerPlan);
    expect(candidates()).toHaveLength(3);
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

  it('shows loading skeleton while servers load and error when listServers fails', async () => {
    let resolveServers!: (v: { servers: typeof SERVERS }) => void;
    const loadingTransport = createRouterTransport((router) => {
      router.service(ServerService, {
        listServers: () =>
          new Promise<{ servers: typeof SERVERS }>((resolve) => {
            resolveServers = resolve;
          }),
      });
    });
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: CONNECT_TRANSPORT, useValue: loadingTransport },
        {
          provide: DIALOG_DATA,
          useValue: { clusterId: 'c1', clusterName: 'pve-prod', operation: 'join', members: MEMBERS, isAdmin: false },
        },
        {
          provide: DialogRef,
          useValue: { close: vi.fn(), disableClose: false, keydownEvents: new Subject(), backdropClick: new Subject() },
        },
        { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() } },
        { provide: ZDialog, useValue: { open: vi.fn(), confirm: vi.fn(() => of(true)) } },
      ],
    });
    const loadingFixture = TestBed.createComponent(MemberPlanDialog);
    loadingFixture.detectChanges();
    await new Promise((r) => setTimeout(r, 0));
    loadingFixture.detectChanges();
    expect(loadingFixture.nativeElement.querySelector(`[aria-label="${P.laedt}"]`)).not.toBeNull();
    resolveServers({ servers: SERVERS });
    await settle(loadingFixture);
    expect(loadingFixture.nativeElement.querySelectorAll('[data-testid="plan-candidate"]')).toHaveLength(3);

    TestBed.resetTestingModule();
    const errorTransport = createRouterTransport((router) => {
      router.service(ServerService, {
        listServers: () => {
          throw new ConnectError('servers down', Code.Unavailable);
        },
      });
    });
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: CONNECT_TRANSPORT, useValue: errorTransport },
        {
          provide: DIALOG_DATA,
          useValue: { clusterId: 'c1', clusterName: 'pve-prod', operation: 'join', members: MEMBERS, isAdmin: false },
        },
        {
          provide: DialogRef,
          useValue: { close: vi.fn(), disableClose: false, keydownEvents: new Subject(), backdropClick: new Subject() },
        },
        { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() } },
        { provide: ZDialog, useValue: { open: vi.fn(), confirm: vi.fn(() => of(true)) } },
      ],
    });
    const errorFixture = TestBed.createComponent(MemberPlanDialog);
    await settle(errorFixture);
    expect(errorFixture.nativeElement.querySelector('[role="alert"]')?.textContent).toContain(P.ladeFehler);
  });

  it('shows empty candidate messages for join when all servers are members and for remove without members', async () => {
    const allMembers = SERVERS.map((s) => ({ serverId: s.id, serverName: s.name }));
    const join = await setup({ operation: 'join', members: allMembers });
    expect(join.testId('plan-no-candidates')?.textContent).toContain(P.keineServer);

    TestBed.resetTestingModule();
    const remove = await setup({ operation: 'remove', members: [] });
    expect(remove.testId('plan-no-candidates')?.textContent).toContain(P.keineMitglieder);
  });

  it('falls back to serverId for unnamed remove members and unchecks only visible items', async () => {
    const remove = await setup({ operation: 'remove', members: [{ serverId: 'srv-9', serverName: '' }] });
    expect(remove.candidates()[0]).toContain('srv-9');

    TestBed.resetTestingModule();
    const join = await setup();
    await join.check('node-05');
    const selectAll = join.el.querySelector<HTMLInputElement>('.picker > z-checkbox input[type="checkbox"]')!;
    expect(selectAll.indeterminate).toBe(true);

    await join.filter('env=prod');
    selectAll.click(); // check node-04
    await settle(join.fixture);
    expect(join.el.textContent).toContain(P.ausgewaehlt(2));
    selectAll.click(); // uncheck node-04 only, node-05 stays selected
    await settle(join.fixture);
    expect(join.el.textContent).toContain(P.ausgewaehlt(1));
    expect(join.testId('plan-hidden-selected')?.textContent).toContain(P.filterAusgeblendet(1));
  });

  it('renders a plan with zero steps and no actions disclosure', async () => {
    const { el, check, submitForm, testId } = await setup(
      {},
      { plan: pveJoinPlan({ steps: [], warnings: [] }) },
    );
    await check('node-04');
    await submitForm();
    expect(testId('plan-view')?.textContent).toContain(P.keineSchritte);
    expect(testId('plan-warnings')).toBeNull();
    expect(el.querySelector('z-disclosure')).toBeNull();
  });

  it('back clears previous execution error, password, and confirmation name', async () => {
    const { el, fixture, check, fill, submitForm, testId } = await setup(
      {},
      { executeFail: new ConnectError('already queued', Code.FailedPrecondition) },
    );
    await check('node-04');
    await submitForm();
    await fill('input[type="password"]', 'pw');
    await submitForm();
    expect(testId('plan-error')).not.toBeNull();
    buttonByText(el, P.zurueck).click();
    await settle(fixture);
    expect(testId('plan-error')).toBeNull();
    await submitForm();
    expect(el.querySelector<HTMLInputElement>('input[type="password"]')?.value).toBe('');
  });

  it('marks a plan as destructive-stale when the panel rejects an operator with PermissionDenied', async () => {
    const { check, submitForm, testId } = await setup(
      { operation: 'remove', isAdmin: false },
      {
        plan: pveRemovePlan({ destructive: false }),
        executeFail: new ConnectError('a destructive plan requires the role admin', Code.PermissionDenied),
      },
    );
    await check('node-03');
    await submitForm();
    await submitForm();
    expect(testId('plan-stale')?.textContent).toContain(P.veraltet.destructive);
    expect((testId('plan-execute') as HTMLButtonElement).disabled).toBe(true);
    expect(testId('plan-replan')).not.toBeNull();
  });

  it('runs real StepUp MFA retry and suppresses error/toast when canceled', async () => {
    const runReal = async (stepUpResult: boolean | undefined) => {
      let execCalls = 0;
      const transport = createRouterTransport((router) => {
        router.service(ServerService, { listServers: () => ({ servers: SERVERS }) });
        router.service(ClusterPluginService, {
          planMembers: () => ({ plan: pveRemovePlan() }),
          executePlan: () => {
            execCalls++;
            if (execCalls === 1) {
              throw new ConnectError('fresh second factor required', Code.PermissionDenied);
            }
            return { jobId: 'job-mfa', plan: pveRemovePlan(), auditId: 'a-mfa' };
          },
        });
        router.service(UpdateService, {
          getJob: (req) => ({ job: testJob({ id: req.jobId, kind: 'clusterplugins.plan', state: JobState.RUNNING }) }),
          async *watchJob(_req, ctx) {
            await new Promise((resolve) => ctx.signal.addEventListener('abort', resolve));
            yield* [];
          },
        });
      });
      const toast = { success: vi.fn(), error: vi.fn(), info: vi.fn(), warning: vi.fn() };
      const zDialog = { open: vi.fn(() => ({ closed: of(stepUpResult) })) };
      const ref = { close: vi.fn(), disableClose: false, keydownEvents: new Subject(), backdropClick: new Subject() };
      TestBed.configureTestingModule({
        providers: [
          provideRouter([]),
          { provide: CONNECT_TRANSPORT, useValue: transport },
          {
            provide: DIALOG_DATA,
            useValue: { clusterId: 'c1', clusterName: 'pve-prod', operation: 'remove', members: MEMBERS, isAdmin: true },
          },
          { provide: DialogRef, useValue: ref },
          { provide: ZToast, useValue: toast },
          { provide: ZDialog, useValue: zDialog },
        ],
      });
      const fixture = TestBed.createComponent(MemberPlanDialog);
      await settle(fixture);
      const el = fixture.nativeElement as HTMLElement;
      const row = [...el.querySelectorAll('[data-testid="plan-candidate"]')].find((r) => label(r).includes('node-03'))!;
      row.querySelector<HTMLInputElement>('input[type="checkbox"]')!.click();
      await settle(fixture);
      el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
      await settle(fixture, 6);
      typeInto(el.querySelector<HTMLInputElement>('input[id$="-confirm"]')!, 'pve-prod');
      await settle(fixture);
      el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
      await settle(fixture, 10);
      return { el, toast, zDialog, execCalls };
    };

    const ok = await runReal(true);
    expect(ok.zDialog.open).toHaveBeenCalled();
    expect(ok.execCalls).toBe(2);
    expect(ok.toast.success).toHaveBeenCalledWith(P.gestartet);
    expect(ok.el.querySelector('[data-testid="job-progress"]')).not.toBeNull();

    TestBed.resetTestingModule();
    const canceled = await runReal(undefined);
    expect(canceled.zDialog.open).toHaveBeenCalled();
    expect(canceled.execCalls).toBe(1);
    expect(canceled.toast.success).not.toHaveBeenCalled();
    expect(canceled.toast.error).not.toHaveBeenCalled();
    expect(canceled.el.querySelector('[data-testid="plan-error"]')).toBeNull();
    expect(canceled.el.querySelector('[data-testid="job-progress"]')).toBeNull();
  });

  it('ignores modified Escape presses and blocks closing while createPlan is running', async () => {
    const { ref, check, submitForm, fixture } = await setup();
    ref.keydownEvents.next(new KeyboardEvent('keydown', { key: 'Escape', ctrlKey: true }));
    ref.keydownEvents.next(new KeyboardEvent('keydown', { key: 'Escape', shiftKey: true }));
    expect(ref.close).not.toHaveBeenCalled();

    let release!: (plan: PluginPlan) => void;
    const api = TestBed.inject(ClusterPluginsApi);
    const spy = vi.spyOn(api, 'planMembers').mockImplementation(
      () =>
        new Promise<PluginPlan>((resolve) => {
          release = resolve;
        }),
    );
    await check('node-04');
    await submitForm();
    // Second submit while busy is ignored.
    await submitForm();
    expect(spy).toHaveBeenCalledTimes(1);

    ref.keydownEvents.next(new KeyboardEvent('keydown', { key: 'Escape' }));
    ref.backdropClick.next(new MouseEvent('click'));
    expect(ref.close).not.toHaveBeenCalled();

    release(pveJoinPlan());
    await settle(fixture, 6);
    ref.keydownEvents.next(new KeyboardEvent('keydown', { key: 'Escape' }));
    expect(ref.close).toHaveBeenCalledWith(undefined);
  });
});
