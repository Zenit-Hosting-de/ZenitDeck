import { TestBed } from '@angular/core/testing';
import {
  FirewallRulesetDiffSchema,
  FirewallWarningKind,
  FirewallWarningSeverity,
  type PlanFirewallResponse,
} from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { create } from '@bufbuild/protobuf';
import { PlanView } from './plan-view';
import { buttonByLabel, find, settle } from './spec-helpers';
import { testPlan, testRule, testWarning } from './testing';
import { TEXTE } from '../../i18n/texte';

const P = TEXTE.firewall.plan;

async function setup(options: {
  plan?: PlanFirewallResponse;
  title?: string;
  canApply?: boolean;
}) {
  TestBed.configureTestingModule({});
  const fixture = TestBed.createComponent(PlanView);
  fixture.componentRef.setInput('plan', options.plan ?? testPlan());
  if (options.title !== undefined) {
    fixture.componentRef.setInput('title', options.title);
  }
  if (options.canApply !== undefined) {
    fixture.componentRef.setInput('canApply', options.canApply);
  }
  const applyRequested = vi.fn();
  const closed = vi.fn();
  fixture.componentInstance.applyRequested.subscribe(applyRequested);
  fixture.componentInstance.closed.subscribe(closed);
  await settle(fixture);
  return { fixture, el: fixture.nativeElement as HTMLElement, applyRequested, closed };
}

describe('PlanView', () => {
  it('renders custom title, summary, added and removed rules, backend, diff and rendered config', async () => {
    const plan = testPlan({
      backend: 'ufw',
      diff: create(FirewallRulesetDiffSchema, {
        added: [testRule({ id: 'add-1', comment: 'Allow HTTPS' })],
        removed: [testRule({ id: 'rem-1', comment: 'Old Telnet' })],
        unchanged: false,
      }),
    });
    const { el, applyRequested, closed } = await setup({
      plan,
      title: 'Custom Plan Title',
      canApply: true,
    });

    expect(find(el, '[data-testid="plan-view"]').textContent).toContain('Custom Plan Title');
    expect(find(el, '[data-testid="plan-summary"]').textContent).toContain(
      '1 Regel kommt hinzu, 1 Regel fällt weg',
    );
    expect(el.textContent).toContain(P.backend('ufw'));
    const rows = [...el.querySelectorAll('[data-testid="plan-change"]')];
    expect(rows).toHaveLength(2);
    expect(rows[0]?.textContent).toContain(P.regelHinzu);
    expect(rows[0]?.textContent).toContain('Allow HTTPS');
    expect(rows[1]?.textContent).toContain(P.regelWeg);
    expect(rows[1]?.textContent).toContain('Old Telnet');
    expect(el.textContent).toContain(P.nativ);

    find<HTMLButtonElement>(el, '[data-testid="plan-apply"]').click();
    expect(applyRequested).toHaveBeenCalledTimes(1);

    buttonByLabel(el, P.schliessen).click();
    expect(closed).toHaveBeenCalledTimes(1);
  });

  it('defaults to the standard title and hides apply when canApply is false', async () => {
    const { el } = await setup({ canApply: false });
    expect(find(el, '[data-testid="plan-view"]').textContent).toContain(P.panel);
    expect(el.querySelector('[data-testid="plan-apply"]')).toBeNull();
    expect(el.querySelector('[data-testid="plan-warnings"]')).toBeNull();
  });

  it('shows danger alert for lockout warnings and warning alert for restriction warnings', async () => {
    const lockout = await setup({
      plan: testPlan({ warnings: [testWarning()] }),
    });
    const lockoutAlert = find(lockout.el, '[data-testid="plan-warnings"]');
    expect(lockoutAlert.classList.contains('z-alert--danger')).toBe(true);
    expect(lockoutAlert.textContent).toContain(P.warnungenTitel(1));
    expect(lockoutAlert.querySelectorAll('[data-testid="plan-warning"]')).toHaveLength(1);

    TestBed.resetTestingModule();
    const restricted = await setup({
      plan: testPlan({
        warnings: [
          testWarning({
            code: 'kubernetes_restricted',
            kind: FirewallWarningKind.KUBERNETES,
            severity: FirewallWarningSeverity.RESTRICTED,
            port: 6443,
            ruleIndex: 1,
          }),
        ],
      }),
    });
    const restrictedAlert = find(restricted.el, '[data-testid="plan-warnings"]');
    expect(restrictedAlert.classList.contains('z-alert--warning')).toBe(true);
    expect(restrictedAlert.textContent).toContain(P.warnungenEinschraenkungTitel(1));
  });

  it('hides apply and shows unchanged text when there are no changes', async () => {
    const { el } = await setup({
      canApply: true,
      plan: testPlan({
        diff: create(FirewallRulesetDiffSchema, { added: [], removed: [], unchanged: true }),
      }),
    });
    expect(find(el, '[data-testid="plan-unchanged"]').textContent).toContain(P.unveraendert);
    expect(el.querySelector('[data-testid="plan-summary"]')).toBeNull();
    expect(el.querySelector('[data-testid="plan-apply"]')).toBeNull();
    expect(el.querySelector('[data-testid="plan-change"]')).toBeNull();
  });

  it('handles missing diff, unknown current state, empty backend, empty nativeDiff and empty rendered config', async () => {
    const { el } = await setup({
      plan: testPlan({
        diff: undefined,
        currentKnown: false,
        backend: '',
        nativeDiff: '',
        rendered: '',
      }),
    });
    expect(el.textContent).toContain(P.aktuellUnbekannt);
    expect(el.textContent).not.toContain('Backend:');
    expect(el.textContent).toContain(P.nativDiffLeer);
    expect(el.textContent).not.toContain(P.nativ);
    expect(el.querySelectorAll('[data-testid="plan-change"]')).toHaveLength(0);
  });
});
