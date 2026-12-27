import { TestBed } from '@angular/core/testing';
import { createRouterTransport } from '@connectrpc/connect';
import { ZToast } from 'zenit-ui';
import {
  FirewallApplyState,
  FirewallService,
  type FirewallApply,
} from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { StepUp } from '../../shared/step-up/step-up';
import { ApplyStatus } from './apply-status';
import { DEFAULT_FIREWALL_SETTINGS, FIREWALL_SETTINGS } from './firewall-settings';
import { find, settle } from './spec-helpers';
import { testApply } from './testing';
import { TEXTE } from '../../i18n/texte';

const A = TEXTE.firewall.anwendung;

async function setup(sequence: FirewallApply[]) {
  let call = 0;
  const rollbacks: string[] = [];
  const transport = createRouterTransport((router) =>
    router.service(FirewallService, {
      getApplyStatus: () => ({ apply: sequence[Math.min(call++, sequence.length - 1)] }),
      rollbackFirewall: (req) => {
        rollbacks.push(req.applyId);
        return { apply: testApply({ state: FirewallApplyState.ROLLED_BACK }) };
      },
    }),
  );
  const toast = { success: vi.fn(), error: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: StepUp, useValue: { run: <T>(fn: () => Promise<T>) => fn() } },
      { provide: FIREWALL_SETTINGS, useValue: { ...DEFAULT_FIREWALL_SETTINGS, statusPollMs: 200 } },
    ],
  });
  const fixture = TestBed.createComponent(ApplyStatus);
  fixture.componentRef.setInput('applyId', 'apply-1');
  fixture.componentRef.setInput('serverId', 'srv-1');
  fixture.componentRef.setInput('canWrite', true);
  const finished = vi.fn();
  fixture.componentInstance.finished.subscribe(finished);
  await settle(fixture);
  return { fixture, el: fixture.nativeElement as HTMLElement, finished, rollbacks, toast };
}

const wait = (ms: number) => new Promise((r) => setTimeout(r, ms));

describe('ApplyStatus', () => {
  it('shows the countdown while waiting and the confirmation at the end', async () => {
    const now = new Date();
    const { fixture, el, finished } = await setup([
      testApply({}, now),
      testApply({ state: FirewallApplyState.CONFIRMED }, now),
    ]);
    expect(find(el, '[data-testid="apply-state"]').textContent).toContain(A.zustand['applied']);
    expect(find(el, '[data-testid="apply-countdown"]').textContent).toMatch(
      /Rollback in [01]:\d\d/,
    );
    expect(el.textContent).toContain(A.angewendetText);

    await wait(300);
    await settle(fixture);
    expect(find(el, '[data-testid="apply-state"]').textContent).toContain(A.zustand['confirmed']);
    expect(el.querySelector('[data-testid="apply-countdown"]')).toBeNull();
    expect(find(el, '[data-testid="apply-outcome"]').textContent).toContain(A.bestaetigtTitel);
    expect(finished).toHaveBeenCalledTimes(1);
  });

  it('reports a rollback by the agent', async () => {
    const { el, finished } = await setup([
      testApply({
        state: FirewallApplyState.ROLLED_BACK,
        error: 'no confirmation before the deadline',
      }),
    ]);
    expect(find(el, '[data-testid="apply-outcome"]').textContent).toContain(A.zurueckTitel);
    expect(el.textContent).toContain('no confirmation before the deadline');
    expect(finished).toHaveBeenCalledWith(
      expect.objectContaining({ state: FirewallApplyState.ROLLED_BACK }),
    );
    expect(el.querySelector('[data-testid="apply-rollback"]')).toBeNull();
  });

  it('rolls a pending apply back on request', async () => {
    const { fixture, el, rollbacks, toast } = await setup([testApply()]);
    find<HTMLButtonElement>(el, '[data-testid="apply-rollback"]').click();
    await settle(fixture, 6);
    expect(rollbacks).toEqual(['apply-1']);
    expect(toast.success).toHaveBeenCalledWith(A.zurueckGestartet);
    fixture.destroy();
  });

  it('does not restart polling or toast when destroyed while rollback is in flight', async () => {
    let resolveRollback!: (value: { apply: FirewallApply }) => void;
    let getCalls = 0;
    const transport = createRouterTransport((router) =>
      router.service(FirewallService, {
        getApplyStatus: () => {
          getCalls++;
          return { apply: testApply() };
        },
        rollbackFirewall: () =>
          new Promise<{ apply: FirewallApply }>((resolve) => {
            resolveRollback = resolve;
          }),
      }),
    );
    const toast = { success: vi.fn(), error: vi.fn() };
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: ZToast, useValue: toast },
        { provide: StepUp, useValue: { run: <T>(fn: () => Promise<T>) => fn() } },
        { provide: FIREWALL_SETTINGS, useValue: { ...DEFAULT_FIREWALL_SETTINGS, statusPollMs: 40 } },
      ],
    });
    const fixture = TestBed.createComponent(ApplyStatus);
    fixture.componentRef.setInput('applyId', 'apply-1');
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.componentRef.setInput('canWrite', true);
    await settle(fixture);

    find<HTMLButtonElement>(fixture.nativeElement as HTMLElement, '[data-testid="apply-rollback"]').click();
    await settle(fixture, 2);
    fixture.destroy();
    const callsAfterDestroy = getCalls;

    resolveRollback({ apply: testApply({ state: FirewallApplyState.ROLLED_BACK }) });
    await wait(160);
    expect(getCalls).toBe(callsAfterDestroy);
    expect(toast.success).not.toHaveBeenCalled();
  });

  it('ignores a stale rollback completion after applyId changes', async () => {
    let resolveRollback!: (value: { apply: FirewallApply }) => void;
    const transport = createRouterTransport((router) =>
      router.service(FirewallService, {
        getApplyStatus: (req) => ({
          apply: testApply({ id: req.applyId, state: FirewallApplyState.APPLIED }),
        }),
        rollbackFirewall: () =>
          new Promise<{ apply: FirewallApply }>((resolve) => {
            resolveRollback = resolve;
          }),
      }),
    );
    const toast = { success: vi.fn(), error: vi.fn() };
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [
        { provide: CONNECT_TRANSPORT, useValue: transport },
        { provide: ZToast, useValue: toast },
        { provide: StepUp, useValue: { run: <T>(fn: () => Promise<T>) => fn() } },
        { provide: FIREWALL_SETTINGS, useValue: { ...DEFAULT_FIREWALL_SETTINGS, statusPollMs: 500 } },
      ],
    });
    const fixture = TestBed.createComponent(ApplyStatus);
    fixture.componentRef.setInput('applyId', 'apply-1');
    fixture.componentRef.setInput('serverId', 'srv-1');
    fixture.componentRef.setInput('canWrite', true);
    await settle(fixture);

    find<HTMLButtonElement>(fixture.nativeElement as HTMLElement, '[data-testid="apply-rollback"]').click();
    await settle(fixture, 2);
    fixture.componentRef.setInput('applyId', 'apply-2');
    await settle(fixture);

    resolveRollback({ apply: testApply({ id: 'apply-1', state: FirewallApplyState.ROLLED_BACK }) });
    await settle(fixture);
    expect(find(fixture.nativeElement as HTMLElement, '[data-testid="apply-state"]').textContent).toContain(
      A.zustand['applied'],
    );
    expect(toast.success).not.toHaveBeenCalled();
    fixture.destroy();
  });
});
