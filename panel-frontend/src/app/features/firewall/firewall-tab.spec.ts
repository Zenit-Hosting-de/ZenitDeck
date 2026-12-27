import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  FirewallApplyState,
  FirewallService,
  type FirewallApply,
  type FirewallTemplate,
  type GetFirewallResponse,
  type PlanFirewallRequest,
  type PlanFirewallResponse,
} from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { ApplyDialog } from './apply-dialog';
import { DEFAULT_FIREWALL_SETTINGS, FIREWALL_SETTINGS } from './firewall-settings';
import { FirewallTab } from './firewall-tab';
import { buttonByLabel, buttonByText, find, settle, typeInto } from './spec-helpers';
import { testApply, testPlan, testState, testTemplate, testWarning } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.firewall;

interface Options {
  role?: Role;
  state?: GetFirewallResponse;
  stateError?: ConnectError;
  serverError?: ConnectError;
  applies?: FirewallApply[];
  templates?: FirewallTemplate[];
  plan?: PlanFirewallResponse;
  planError?: ConnectError;
  rollbackError?: ConnectError;
  confirmResult?: boolean;
  dialogResult?: unknown;
  stepUpRun?: <T>(fn: () => Promise<T>) => Promise<T>;
}

async function setup(options: Options = {}) {
  const plans: PlanFirewallRequest[] = [];
  const rollbacks: { applyId: string; force: boolean; confirmName: string }[] = [];
  let listTemplatesCalls = 0;
  let getFirewallCalls = 0;
  let failStateOnce = !!options.stateError;
  const transport = createRouterTransport((router) => {
    router.service(FirewallService, {
      getFirewall: () => {
        getFirewallCalls++;
        if (failStateOnce) {
          failStateOnce = false;
          throw options.stateError;
        }
        return options.state ?? testState();
      },
      listApplies: () => ({
        applies: options.applies ?? [
          testApply({
            id: 'apply-old',
            state: FirewallApplyState.CONFIRMED,
            previousRuleset: testState().ruleset,
            createdAt: timestampFromDate(new Date('2026-12-06T10:00:00Z')),
          }),
        ],
      }),
      listTemplates: () => {
        listTemplatesCalls++;
        return {
          templates: options.templates ?? [
            testTemplate({ name: 'k3s node', ruleset: { inputPolicy: 2, rules: [] } }),
          ],
        };
      },
      planFirewall: (req) => {
        plans.push(req);
        if (options.planError) {
          throw options.planError;
        }
        return options.plan ?? testPlan();
      },
      getApplyStatus: (req) => ({ apply: testApply({ id: req.applyId }) }),
      rollbackFirewall: (req) => {
        rollbacks.push({ applyId: req.applyId, force: req.force, confirmName: req.confirmName });
        if (options.rollbackError) {
          throw options.rollbackError;
        }
        return { revertApplyId: 'apply-revert', jobId: 'job-r' };
      },
    });
    router.service(ServerService, {
      getServer: () => {
        if (options.serverError) {
          throw options.serverError;
        }
        return { server: { id: 'srv-1', name: 'web-01' } };
      },
    });
  });
  const dialog = {
    open: vi.fn(() => ({ closed: of(options.dialogResult) })),
    confirm: vi.fn(() => of(options.confirmResult ?? true)),
  };
  const toast = { success: vi.fn(), error: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      {
        provide: StepUp,
        useValue: { run: options.stepUpRun ?? (<T>(fn: () => Promise<T>) => fn()) },
      },
      {
        provide: FIREWALL_SETTINGS,
        useValue: { ...DEFAULT_FIREWALL_SETTINGS, statusPollMs: 60_000 },
      },
    ],
  });
  const fixture = TestBed.createComponent(FirewallTab);
  fixture.componentRef.setInput('serverId', 'srv-1');
  fixture.componentRef.setInput('role', options.role ?? Role.OPERATOR);
  await settle(fixture, 6);
  const el = fixture.nativeElement as HTMLElement;
  const comments = () =>
    [...el.querySelectorAll('[data-testid="rule-comment"]')].map((c) => c.textContent?.trim());
  return {
    fixture,
    el,
    dialog,
    toast,
    plans,
    rollbacks,
    comments,
    get listTemplatesCalls() {
      return listTemplatesCalls;
    },
    get getFirewallCalls() {
      return getFirewallCalls;
    },
  };
}

describe('FirewallTab', () => {
  it('shows backend, rules and foreign rules read-only for the role readonly without loading templates', async () => {
    const ctx = await setup({ role: Role.READONLY });
    const { el, comments } = ctx;
    const status = find(el, '[data-testid="firewall-status"]').textContent ?? '';
    expect(status).toContain('nftables');
    expect(status).toContain(T.status.aktivJa);
    expect(status).toContain(T.status.verwaltetJa);
    expect(comments()).toEqual(['SSH admin', 'Web']);
    expect(ctx.listTemplatesCalls).toBe(0);
    expect(el.querySelector('[data-testid="readonly-hint"]')).not.toBeNull();
    expect(el.querySelector('[data-testid="rule-add"]')).toBeNull();
    expect(el.querySelector('[data-testid="plan-create"]')).toBeNull();
    expect(el.querySelector('[data-testid="apply-revert"]')).toBeNull();
    const foreign = find(el, '[data-testid="foreign-rules"]');
    expect(foreign.textContent).toContain('1 Regel, nur lesbar');
    expect(foreign.querySelector('[data-testid="foreign-rule"]')?.textContent).toContain(
      'table inet docker',
    );
    expect(el.querySelectorAll('[data-testid="apply-row"]')).toHaveLength(1);
  });

  it('grants full edit and template loading for ADMIN', async () => {
    const ctx = await setup({ role: Role.ADMIN });
    expect(ctx.listTemplatesCalls).toBe(1);
    expect(ctx.el.querySelector('[data-testid="plan-create"]')).not.toBeNull();
    expect(ctx.el.querySelector('[data-testid="apply-revert"]')).not.toBeNull();
  });

  it('shows skeleton while loading initial firewall state', async () => {
    let resolveState!: (value: GetFirewallResponse) => void;
    const transport = createRouterTransport((router) => {
      router.service(FirewallService, {
        getFirewall: () =>
          new Promise<GetFirewallResponse>((resolve) => {
            resolveState = resolve;
          }),
        listApplies: () => ({ applies: [] }),
        listTemplates: () => ({ templates: [] }),
      });
      router.service(ServerService, {
        getServer: () => ({ server: { id: 'srv-1', name: 'web-01' } }),
      });
    });
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: ZDialog, useValue: { open: vi.fn(), confirm: vi.fn() } },
        { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn() } },
        { provide: StepUp, useValue: { run: <T>(fn: () => Promise<T>) => fn() } },
      ],
    });
    const fixture = TestBed.createComponent(FirewallTab);
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.componentRef.setInput('role', Role.OPERATOR);
    fixture.detectChanges();
    await new Promise((r) => setTimeout(r, 0));
    fixture.detectChanges();
    expect((fixture.nativeElement as HTMLElement).querySelectorAll('z-skeleton').length).toBe(3);
    resolveState(testState());
    await settle(fixture, 4);
    expect((fixture.nativeElement as HTMLElement).querySelectorAll('z-skeleton').length).toBe(0);
    fixture.destroy();
  });

  it('shows load error and retries on button click', async () => {
    const ctx = await setup({ stateError: new ConnectError('down', Code.Unavailable) });
    expect(find(ctx.el, '[data-testid="load-error"]').textContent).toContain(
      T.fehler.offline,
    );
    buttonByText(ctx.el, T.erneutLaden).click();
    await settle(ctx.fixture, 6);
    expect(ctx.getFirewallCalls).toBe(2);
    expect(ctx.el.querySelector('[data-testid="load-error"]')).toBeNull();
    expect(ctx.el.querySelector('[data-testid="firewall-status"]')).not.toBeNull();
  });

  it('shows observe error, current warnings, inactive notice, and read-only when backend missing', async () => {
    const observe = await setup({ state: testState({ observeError: 'nft failed' }) });
    expect(find(observe.el, '[data-testid="observe-error"]').textContent).toContain('nft failed');
    expect(observe.el.querySelector('[data-testid="plan-create"]')).toBeNull();

    TestBed.resetTestingModule();
    const warned = await setup({ state: testState({ warnings: [testWarning()] }) });
    expect(find(warned.el, '[data-testid="current-warnings"]').textContent).toContain(
      'SSH wird für alle Adressen blockiert.',
    );

    TestBed.resetTestingModule();
    const inactive = await setup({ state: testState({ active: false }) });
    expect(inactive.el.textContent).toContain(T.status.inaktivTitel);

    TestBed.resetTestingModule();
    const noBackend = await setup({
      state: testState({ backend: '', unmanagedRules: [] }),
      applies: [],
      templates: [],
    });
    expect(noBackend.el.querySelector('[data-testid="plan-create"]')).toBeNull();
    expect(noBackend.el.textContent).toContain(T.verlauf.leer);
    expect(noBackend.el.querySelector('#fw-template')).toBeNull();
  });

  it('edits a draft, plans it and shows the lockout warnings prominently', async () => {
    const plan = testPlan({ warnings: [testWarning()], requiresConfirmation: true });
    const { fixture, el, plans, comments } = await setup({ plan });
    expect(el.querySelector('[data-testid="draft-badge"]')).toBeNull();
    buttonByLabel(el, T.regeln.entfernen(2)).click();
    await settle(fixture);
    expect(comments()).toEqual(['SSH admin']);
    expect(el.querySelector('[data-testid="draft-badge"]')).not.toBeNull();

    find<HTMLButtonElement>(el, '[data-testid="plan-create"]').click();
    await settle(fixture, 6);
    expect(plans).toHaveLength(1);
    expect(plans[0]?.serverId).toBe('srv-1');
    expect(plans[0]?.ruleset?.rules.map((r) => r.id)).toEqual(['ssh']);

    const warnings = find(el, '[data-testid="plan-warnings"]');
    expect(warnings.classList.contains('z-alert--danger')).toBe(true);
    expect(warnings.textContent).toContain('SSH wird für alle Adressen blockiert.');
    expect(find(el, '[data-testid="diff-view"]').textContent).toContain('+  udp dport 53 accept');
    expect(find(el, '[data-testid="plan-summary"]').textContent).toContain('1 Regel kommt hinzu');

    // Editing again discards the plan.
    buttonByLabel(el, T.regeln.entfernen(1)).click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="plan-view"]')).toBeNull();
  });

  it('shows plan errors with detail when planning fails', async () => {
    const { fixture, el } = await setup({
      planError: new ConnectError('invalid rule syntax', Code.InvalidArgument),
    });
    find<HTMLButtonElement>(el, '[data-testid="plan-create"]').click();
    await settle(fixture, 6);
    const err = find(el, '[data-testid="plan-error"]');
    expect(err.textContent).toContain(T.fehler.ungueltig);
    expect(err.textContent).toContain('invalid rule syntax');
    expect(el.querySelector('[data-testid="plan-view"]')).toBeNull();
  });

  it('opens the apply dialog with the plan and follows the started apply', async () => {
    const { fixture, el, dialog, toast } = await setup({
      dialogResult: { applyId: 'apply-2', jobId: 'job-2', warnings: [] },
    });
    find<HTMLButtonElement>(el, '[data-testid="plan-create"]').click();
    await settle(fixture, 6);
    find<HTMLButtonElement>(el, '[data-testid="plan-apply"]').click();
    await settle(fixture, 6);
    expect(dialog.open).toHaveBeenCalledTimes(1);
    const [component, config] = dialog.open.mock.calls[0] as unknown as [
      unknown,
      { data: Record<string, unknown> },
    ];
    expect(component).toBe(ApplyDialog);
    expect(config.data).toEqual(
      expect.objectContaining({
        serverId: 'srv-1',
        serverName: 'web-01',
        expectedCurrentHash: 'abc123def4567890abc',
      }),
    );
    expect(toast.success).toHaveBeenCalledWith(T.anwendung.gestartet);
    expect(el.querySelector('[data-testid="plan-view"]')).toBeNull();
    expect(find(el, '[data-testid="apply-status"]').textContent).toContain(
      T.anwendung.zustand['applied'],
    );
    buttonByLabel(el, T.anwendung.schliessen).click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="apply-status"]')).toBeNull();
    fixture.destroy();
  });

  it('passes empty expectedCurrentHash when unmanaged, falls back serverName, and ignores canceled apply dialog', async () => {
    const { fixture, el, dialog, toast } = await setup({
      state: testState({ managed: false, rulesetHash: 'ignored' }),
      serverError: new ConnectError('missing', Code.NotFound),
      dialogResult: undefined,
    });
    find<HTMLButtonElement>(el, '[data-testid="plan-create"]').click();
    await settle(fixture, 6);
    find<HTMLButtonElement>(el, '[data-testid="plan-apply"]').click();
    await settle(fixture, 6);
    const [, config] = dialog.open.mock.calls[0] as unknown as [
      unknown,
      { data: Record<string, unknown> },
    ];
    expect(config.data).toEqual(
      expect.objectContaining({
        serverName: 'srv-1',
        expectedCurrentHash: '',
      }),
    );
    expect(toast.success).not.toHaveBeenCalled();
    expect(el.querySelector('[data-testid="apply-status"]')).toBeNull();
    expect(el.querySelector('[data-testid="plan-view"]')).not.toBeNull();
  });

  it('shows a pending apply and its rollback deadline', async () => {
    const { fixture, el } = await setup({
      state: testState({
        pendingApplyId: 'apply-7',
        pendingRollbackDeadline: timestampFromDate(new Date(Date.now() + 45_000)),
      }),
    });
    expect(find(el, '[data-testid="pending-alert"]').textContent).toContain(
      T.status.ausstehendTitel,
    );
    expect(el.querySelector('[data-testid="apply-status"]')).not.toBeNull();
    fixture.destroy();
  });

  it('keeps the editor read-only while the agent is offline', async () => {
    const { el } = await setup({ state: testState({ connected: false }) });
    expect(find(el, '[data-testid="offline-alert"]').textContent).toContain('nicht verbunden');
    expect(el.querySelector('[data-testid="rule-add"]')).toBeNull();
    expect(el.querySelector('[data-testid="plan-create"]')).toBeNull();
  });

  it('loads a template into the draft and discards it again', async () => {
    const { fixture, el, comments, toast } = await setup();
    expect(find<HTMLButtonElement>(el, '[data-testid="template-load"]').disabled).toBe(true);
    typeInto(find<HTMLSelectElement>(el, '#fw-template'), 'k3s node');
    await settle(fixture);
    find<HTMLButtonElement>(el, '[data-testid="template-load"]').click();
    await settle(fixture);
    expect(comments()).toEqual([]);
    expect(toast.success).toHaveBeenCalledWith(T.regeln.vorlageGeladen('k3s node'));
    find<HTMLButtonElement>(el, '[data-testid="draft-discard"]').click();
    await settle(fixture);
    expect(comments()).toEqual(['SSH admin', 'Web']);
  });

  it('shows revert only for the newest confirmed apply with previousRuleset and opens history apply status', async () => {
    const olderConfirmed = testApply({
      id: 'apply-1',
      state: FirewallApplyState.CONFIRMED,
      previousRuleset: testState().ruleset,
    });
    const newestFailed = testApply({
      id: 'apply-2',
      state: FirewallApplyState.FAILED,
      previousRuleset: testState().ruleset,
    });
    const { fixture, el } = await setup({ applies: [newestFailed, olderConfirmed] });
    expect(el.querySelectorAll('[data-testid="apply-row"]')).toHaveLength(2);
    expect(el.querySelector('[data-testid="apply-revert"]')).toBeNull();

    buttonByText(el, T.verlauf.anzeigen).click();
    await settle(fixture, 6);
    expect(el.querySelector('[data-testid="apply-status"]')).not.toBeNull();
    fixture.destroy();
  });

  it('reverts the latest confirmed apply after confirming the server name', async () => {
    const { fixture, el, dialog, rollbacks, toast } = await setup();
    find<HTMLButtonElement>(el, '[data-testid="apply-revert"]').click();
    await settle(fixture, 6);
    expect(dialog.confirm).toHaveBeenCalledWith(
      expect.objectContaining({ requireText: 'web-01', danger: true }),
    );
    expect(rollbacks).toEqual([{ applyId: 'apply-old', force: true, confirmName: 'web-01' }]);
    expect(toast.success).toHaveBeenCalledWith(T.verlauf.rueckgaengigGestartet);
    expect(el.querySelector('[data-testid="apply-status"]')).not.toBeNull();
    fixture.destroy();
  });

  it('handles canceled revert confirmation and revert errors including StepUpCanceledError', async () => {
    const canceled = await setup({ confirmResult: false });
    find<HTMLButtonElement>(canceled.el, '[data-testid="apply-revert"]').click();
    await settle(canceled.fixture, 6);
    expect(canceled.rollbacks).toHaveLength(0);

    TestBed.resetTestingModule();
    const failed = await setup({
      rollbackError: new ConnectError('agent not connected', Code.FailedPrecondition),
    });
    find<HTMLButtonElement>(failed.el, '[data-testid="apply-revert"]').click();
    await settle(failed.fixture, 6);
    expect(failed.toast.error).toHaveBeenCalledWith(T.fehler.nichtVerbunden, {
      title: T.anwendung.zurueckFehler,
    });

    TestBed.resetTestingModule();
    const mfaCanceled = await setup({
      stepUpRun: () => Promise.reject(new StepUpCanceledError()),
    });
    find<HTMLButtonElement>(mfaCanceled.el, '[data-testid="apply-revert"]').click();
    await settle(mfaCanceled.fixture, 6);
    expect(mfaCanceled.toast.error).toHaveBeenCalledWith(T.fehler.abgebrochen, {
      title: T.anwendung.zurueckFehler,
    });
  });
});
