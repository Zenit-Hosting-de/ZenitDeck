import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  FirewallApplyState,
  FirewallService,
  type GetFirewallResponse,
  type PlanFirewallRequest,
  type PlanFirewallResponse,
} from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUp } from '../../shared/step-up/step-up';
import { ApplyDialog } from './apply-dialog';
import { DEFAULT_FIREWALL_SETTINGS, FIREWALL_SETTINGS } from './firewall-settings';
import { FirewallTab } from './firewall-tab';
import { buttonByLabel, find, settle, typeInto } from './spec-helpers';
import { testApply, testPlan, testState, testTemplate, testWarning } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.firewall;

interface Options {
  role?: Role;
  state?: GetFirewallResponse;
  plan?: PlanFirewallResponse;
  dialogResult?: unknown;
}

async function setup(options: Options = {}) {
  const plans: PlanFirewallRequest[] = [];
  const rollbacks: { applyId: string; force: boolean; confirmName: string }[] = [];
  const transport = createRouterTransport((router) => {
    router.service(FirewallService, {
      getFirewall: () => options.state ?? testState(),
      listApplies: () => ({
        applies: [
          testApply({
            id: 'apply-old',
            state: FirewallApplyState.CONFIRMED,
            previousRuleset: testState().ruleset,
            createdAt: timestampFromDate(new Date('2026-12-06T10:00:00Z')),
          }),
        ],
      }),
      listTemplates: () => ({
        templates: [testTemplate({ name: 'k3s node', ruleset: { inputPolicy: 2, rules: [] } })],
      }),
      planFirewall: (req) => {
        plans.push(req);
        return options.plan ?? testPlan();
      },
      getApplyStatus: (req) => ({ apply: testApply({ id: req.applyId }) }),
      rollbackFirewall: (req) => {
        rollbacks.push({ applyId: req.applyId, force: req.force, confirmName: req.confirmName });
        return { revertApplyId: 'apply-revert', jobId: 'job-r' };
      },
    });
    router.service(ServerService, {
      getServer: () => ({ server: { id: 'srv-1', name: 'web-01' } }),
    });
  });
  const dialog = {
    open: vi.fn(() => ({ closed: of(options.dialogResult) })),
    confirm: vi.fn(() => of(true)),
  };
  const toast = { success: vi.fn(), error: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZDialog, useValue: dialog },
      { provide: ZToast, useValue: toast },
      { provide: StepUp, useValue: { run: <T>(fn: () => Promise<T>) => fn() } },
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
  return { fixture, el, dialog, toast, plans, rollbacks, comments };
}

describe('FirewallTab', () => {
  it('shows backend, rules and foreign rules read-only for the role readonly', async () => {
    const { el, comments } = await setup({ role: Role.READONLY });
    const status = find(el, '[data-testid="firewall-status"]').textContent ?? '';
    expect(status).toContain('nftables');
    expect(status).toContain(T.status.aktivJa);
    expect(status).toContain(T.status.verwaltetJa);
    expect(comments()).toEqual(['SSH admin', 'Web']);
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
    fixture.destroy();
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
});
