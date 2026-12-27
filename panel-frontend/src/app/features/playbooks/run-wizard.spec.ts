import { signal } from '@angular/core';
import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { PlaybookPlanSchema } from '../../../gen/zenitdeck/api/v1/playbooks_pb';
import { ServerApi } from '../../core/api/server-api';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { Session } from '../../core/auth/session';
import { TEXTE } from '../../i18n/texte';
import { ClustersApi } from '../clusters/clusters-api';
import { PlaybooksApi } from './playbooks-api';
import { DEFAULT_PLAYBOOKS_SETTINGS, PLAYBOOKS_SETTINGS } from './playbooks-settings';
import { PlaybookRunWizard } from './run-wizard';
import { newCalls, playbooksTransport, testPlan, testPlaybook } from './testing';

const T = TEXTE.playbooks;
const W = T.wizard;

async function settle(fixture: ComponentFixture<unknown>, rounds = 6): Promise<void> {
  for (let i = 0; i < rounds; i++) {
    await new Promise((r) => setTimeout(r, 0));
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

function q<T extends Element = HTMLElement>(el: HTMLElement, testid: string): T {
  const found = el.querySelector<T>(`[data-testid="${testid}"]`);
  if (!found) {
    throw new Error(`no ${testid}`);
  }
  return found;
}

function setText(el: HTMLInputElement | HTMLTextAreaElement, value: string): void {
  el.value = value;
  el.dispatchEvent(new Event('input'));
}

function checkboxByText(root: HTMLElement, text: string): HTMLInputElement {
  const lab = [...root.querySelectorAll<HTMLLabelElement>('label')].find((l) =>
    l.textContent?.trim().includes(text),
  );
  const input = lab?.querySelector<HTMLInputElement>('input[type="checkbox"]');
  if (!input) {
    throw new Error(`no checkbox ${text}`);
  }
  return input;
}

function fieldByLabel<T extends HTMLElement>(root: HTMLElement, label: string): T {
  const lab = [...root.querySelectorAll<HTMLLabelElement>('label')].find(
    (l) => l.textContent?.trim() === label,
  );
  if (!lab?.htmlFor) {
    throw new Error(`no label ${label}`);
  }
  const el = root.ownerDocument.getElementById(lab.htmlFor) as T | null;
  if (!el) {
    throw new Error(`no control for label ${label}`);
  }
  return el;
}

function setup(role = Role.OPERATOR) {
  const calls = newCalls();
  const dialog = { confirm: vi.fn(() => of(true)), open: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: playbooksTransport(calls) },
      { provide: ZDialog, useValue: dialog },
      { provide: Session, useValue: { user: signal({ role }) } },
      { provide: PLAYBOOKS_SETTINGS, useValue: DEFAULT_PLAYBOOKS_SETTINGS },
    ],
  });
  return {
    calls,
    dialog,
    api: TestBed.inject(PlaybooksApi),
    serverApi: TestBed.inject(ServerApi),
    clustersApi: TestBed.inject(ClustersApi),
  };
}

describe('PlaybookRunWizard (expanded)', () => {
  it('renders all parameter types, validates them on next, and submits typed params JSON', async () => {
    const { calls } = setup();
    const fixture = TestBed.createComponent(PlaybookRunWizard);
    fixture.componentRef.setInput('id', 'pb-1');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    // Duplicate entries in list param and invalid pattern in string param block next().
    setText(q<HTMLTextAreaElement>(el, 'param-ntp'), 'a\na');
    setText(q<HTMLInputElement>(el, 'param-unit'), 'BAD!');
    q<HTMLButtonElement>(el, 'wizard-next').click();
    await settle(fixture);
    expect(el.textContent).toContain(W.fehler.doppelt);
    expect(el.textContent).toContain(W.fehler.muster);
    expect(el.querySelector('[data-testid="wizard-plan"]')).toBeNull();

    setText(q<HTMLInputElement>(el, 'param-port'), '');
    q<HTMLButtonElement>(el, 'wizard-next').click();
    await settle(fixture);
    // port has a default, so empty int omits it instead of requiring it.
    expect(el.textContent).not.toContain(W.fehler.pflicht);

    setText(q<HTMLTextAreaElement>(el, 'param-ntp'), 'ntp1.example\nntp2.example');
    setText(q<HTMLInputElement>(el, 'param-unit'), 'caddy.service');
    const mode = q<HTMLSelectElement>(el, 'param-mode');
    mode.value = 'b';
    mode.dispatchEvent(new Event('change'));
    checkboxByText(el, 'fw').click();
    await settle(fixture);

    q<HTMLButtonElement>(el, 'wizard-next').click();
    await settle(fixture);

    // Select all servers via "Alle Server" checkbox and verify indeterminate state.
    const allBox = checkboxByText(el, W.serverAlle);
    q<HTMLElement>(el, 'server-web-1').querySelector('input')!.click();
    await settle(fixture);
    expect(allBox.indeterminate).toBe(true);
    allBox.click();
    await settle(fixture);
    expect(allBox.checked).toBe(true);

    q<HTMLButtonElement>(el, 'wizard-plan').click();
    await settle(fixture);

    expect(calls.plans).toHaveLength(1);
    expect(JSON.parse(calls.plans[0].paramsJson)).toEqual({
      unit: 'caddy.service',
      fw: false,
      mode: 'b',
      ntp: ['ntp1.example', 'ntp2.example'],
    });
    expect(calls.plans[0].target?.target).toEqual({
      case: 'servers',
      value: expect.objectContaining({ serverIds: ['srv-1', 'srv-2'] }),
    });
    fixture.destroy();
  });

  it('supports cluster target selection, role parsing, and includeMaintenance', async () => {
    const { calls } = setup();
    const fixture = TestBed.createComponent(PlaybookRunWizard);
    fixture.componentRef.setInput('id', 'pb-1');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    q<HTMLButtonElement>(el, 'wizard-next').click();
    await settle(fixture);

    const radios = [...el.querySelectorAll<HTMLInputElement>('input[type="radio"]')];
    radios[1].click();
    await settle(fixture);

    // Missing cluster blocks planPlaybook and shows validation message.
    q<HTMLButtonElement>(el, 'wizard-plan').click();
    await settle(fixture);
    expect(calls.plans).toHaveLength(0);
    expect(el.textContent).toContain(W.fehler.cluster);

    const clusterSelect = q<HTMLSelectElement>(el, 'target-cluster');
    clusterSelect.value = 'cl-1';
    clusterSelect.dispatchEvent(new Event('change'));
    setText(fieldByLabel<HTMLInputElement>(el, W.rollen), 'web, db  cache');
    checkboxByText(el, W.wartung).click();
    await settle(fixture);

    q<HTMLButtonElement>(el, 'wizard-plan').click();
    await settle(fixture);

    expect(calls.plans).toHaveLength(1);
    expect(calls.plans[0].includeMaintenance).toBe(true);
    expect(calls.plans[0].target?.target).toEqual({
      case: 'cluster',
      value: expect.objectContaining({ clusterId: 'cl-1', roles: ['web', 'db', 'cache'] }),
    });
    fixture.destroy();
  });

  it('renders empty parameters, empty server list, sorted servers, and disables next when all servers are skipped', async () => {
    const { api, serverApi } = setup();
    vi.spyOn(api, 'getPlaybook').mockResolvedValueOnce(
      testPlaybook({
        destructive: false,
        definitionJson: JSON.stringify({ name: 'noop', title: 'Noop', steps: [{ id: 's1', name: 'A', kind: 'service', action: {} }] }),
      }),
    );
    vi.spyOn(serverApi, 'listServers').mockResolvedValueOnce([]);

    const fixture = TestBed.createComponent(PlaybookRunWizard);
    fixture.componentRef.setInput('id', 'pb-empty');
    await settle(fixture);
    let el = fixture.nativeElement as HTMLElement;
    expect(el.textContent).toContain(W.keineParameter);

    q<HTMLButtonElement>(el, 'wizard-next').click();
    await settle(fixture);
    expect(el.textContent).toContain(W.keineServer);

    // Reload with unsorted servers and an all-skipped plan.
    vi.spyOn(serverApi, 'listServers').mockResolvedValueOnce([
      { id: 'srv-z', name: 'zeta' },
      { id: 'srv-a', name: 'alpha' },
    ] as never);
    vi.spyOn(api, 'planPlaybook').mockResolvedValueOnce(
      create(PlaybookPlanSchema, {
        id: 'plan-1',
        playbookId: 'pb-1',
        playbookName: 'demo',
        destructive: true,
        paramsJson: '{}',
        expiresAt: timestampFromDate(new Date('2026-12-01T12:00:00Z')),
        servers: [
          {
            serverId: 'srv-a',
            serverName: 'alpha',
            skipped: true,
            skipReason: 'maintenance',
            warnings: ['node paused'],
            steps: [],
          },
        ],
      }),
    );
    fixture.componentRef.setInput('id', 'pb-1');
    await settle(fixture);
    el = fixture.nativeElement as HTMLElement;
    q<HTMLButtonElement>(el, 'wizard-next').click();
    await settle(fixture);

    const serverOrder = [...el.querySelectorAll('[data-testid^="server-"]')].map((n) => n.textContent?.trim());
    expect(serverOrder).toEqual(['alpha', 'zeta']);
    q<HTMLElement>(el, 'server-alpha').querySelector('input')!.click();
    await settle(fixture);
    q<HTMLButtonElement>(el, 'wizard-plan').click();
    await settle(fixture);

    expect(el.textContent).toContain('maintenance');
    expect(el.textContent).toContain('node paused');
    expect(q<HTMLButtonElement>(el, 'wizard-next').disabled).toBe(true);
    fixture.destroy();
  });

  it('shows plan error, supports non-destructive execution, and blocks invalid strategy form', async () => {
    const { api, calls } = setup();
    const nonDestructivePlan = testPlan();
    nonDestructivePlan.destructive = false;
    const planSpy = vi
      .spyOn(api, 'planPlaybook')
      .mockRejectedValueOnce(new ConnectError('plan failed', Code.InvalidArgument))
      .mockResolvedValueOnce(nonDestructivePlan);

    const fixture = TestBed.createComponent(PlaybookRunWizard);
    fixture.componentRef.setInput('id', 'pb-1');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    q<HTMLButtonElement>(el, 'wizard-next').click();
    await settle(fixture);
    q<HTMLElement>(el, 'server-web-1').querySelector('input')!.click();
    await settle(fixture);
    q<HTMLButtonElement>(el, 'wizard-plan').click();
    await settle(fixture);

    expect(q(el, 'wizard-error').textContent).toContain(W.planFehlerTitel);
    expect(q(el, 'wizard-error').textContent).toContain('plan failed');

    q<HTMLButtonElement>(el, 'wizard-plan').click();
    await settle(fixture);
    expect(planSpy).toHaveBeenCalledTimes(2);
    expect(el.querySelector('[data-testid="wizard-error"]')).toBeNull();
    expect(q(el, 'plan').textContent).toContain('step fw: replaces the firewall');
    expect(q(el, 'plan').textContent).toContain('os_family is unknown');

    q<HTMLButtonElement>(el, 'wizard-next').click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="confirm-name"]')).toBeNull();

    // Invalid batch size (-1; 0 is valid) blocks start().
    const batch = fieldByLabel<HTMLInputElement>(el, TEXTE.rollouts.strategie.batchGroesse);
    setText(batch, '-1');
    await settle(fixture);
    q<HTMLButtonElement>(el, 'wizard-start').click();
    await settle(fixture);
    expect(calls.runs).toHaveLength(0);

    setText(batch, '2');
    await settle(fixture);
    q<HTMLButtonElement>(el, 'wizard-start').click();
    await settle(fixture);

    expect(calls.runs).toHaveLength(1);
    expect(calls.runs[0].confirmName).toBe('');
    expect(calls.runs[0].strategy?.batchSize).toBe(2);
    expect(el.querySelector('a[href="/rollouts/ro-1"]')).not.toBeNull();
    expect(q(el, 'open-run').getAttribute('href')).toBe('/playbooks/runs/plan-1');
    fixture.destroy();
  });

  it('silently cancels when StepUp dialog is dismissed and surfaces retry or non-MFA errors', async () => {
    const { calls, dialog } = setup(Role.ADMIN);
    dialog.open.mockReturnValueOnce({ closed: of(false) });
    const mfaErr = new ConnectError(
      'playbooks: permission denied: require a fresh second factor',
      Code.PermissionDenied,
    );
    calls.runErrors.push(mfaErr);

    const fixture = TestBed.createComponent(PlaybookRunWizard);
    fixture.componentRef.setInput('id', 'pb-1');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    q<HTMLButtonElement>(el, 'wizard-next').click();
    await settle(fixture);
    q<HTMLElement>(el, 'server-web-1').querySelector('input')!.click();
    await settle(fixture);
    q<HTMLButtonElement>(el, 'wizard-plan').click();
    await settle(fixture);
    q<HTMLButtonElement>(el, 'wizard-next').click();
    await settle(fixture);

    // Mismatched confirm name shows inline error and blocks start().
    setText(q<HTMLInputElement>(el, 'confirm-name'), 'wrong');
    q<HTMLButtonElement>(el, 'wizard-start').click();
    await settle(fixture);
    expect(el.textContent).toContain(W.bestaetigenFehler);
    expect(calls.runs).toHaveLength(0);

    // Valid confirm name triggers MFA prompt; canceling must not retry or show error alert.
    setText(q<HTMLInputElement>(el, 'confirm-name'), 'demo');
    q<HTMLButtonElement>(el, 'wizard-start').click();
    await settle(fixture, 8);
    expect(dialog.open).toHaveBeenCalledTimes(1);
    expect(calls.runs).toHaveLength(1);
    expect(el.querySelector('[data-testid="wizard-error"]')).toBeNull();
    expect(el.querySelector('[data-testid="progress"]')).toBeNull();

    // Non-MFA error does not open StepUp dialog and shows startFehlerTitel.
    calls.runErrors.push(new ConnectError('server exploded', Code.Internal));
    q<HTMLButtonElement>(el, 'wizard-start').click();
    await settle(fixture, 8);
    expect(dialog.open).toHaveBeenCalledTimes(1);
    expect(calls.runs).toHaveLength(2);
    expect(q(el, 'wizard-error').textContent).toContain(W.startFehlerTitel);
    expect(q(el, 'wizard-error').textContent).toContain('server exploded');

    // StepUp verified retry that fails with a non-MFA error surfaces the error without re-prompting.
    dialog.open.mockReturnValueOnce({ closed: of(true) });
    calls.runErrors.push(mfaErr, new ConnectError('retry denied', Code.FailedPrecondition));
    q<HTMLButtonElement>(el, 'wizard-start').click();
    await settle(fixture, 10);
    expect(dialog.open).toHaveBeenCalledTimes(2);
    expect(calls.runs).toHaveLength(4);
    expect(q(el, 'wizard-error').textContent).toContain('retry denied');
    fixture.destroy();
  });

  it('handles empty id, load errors, and ignores stale plan responses after route id changes', async () => {
    const { api } = setup();
    const getPlaybook = vi.spyOn(api, 'getPlaybook');

    const fixture = TestBed.createComponent(PlaybookRunWizard);
    fixture.componentRef.setInput('id', '');
    await settle(fixture);
    expect(getPlaybook).not.toHaveBeenCalled();

    getPlaybook.mockRejectedValueOnce(new ConnectError('cannot load', Code.Unavailable));
    fixture.componentRef.setInput('id', 'pb-bad');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(q(el, 'wizard-error').textContent).toContain(T.ladeFehlerTitel);
    expect(q(el, 'wizard-error').textContent).toContain('cannot load');

    // Stale plan response after switching id must not jump to step 2.
    let resolvePlan!: (value: ReturnType<typeof testPlan>) => void;
    vi.spyOn(api, 'planPlaybook').mockReturnValueOnce(
      new Promise((resolve) => {
        resolvePlan = resolve;
      }),
    );
    fixture.componentRef.setInput('id', 'pb-1');
    await settle(fixture);
    q<HTMLButtonElement>(el, 'wizard-next').click();
    await settle(fixture);
    q<HTMLElement>(el, 'server-web-1').querySelector('input')!.click();
    await settle(fixture);
    q<HTMLButtonElement>(el, 'wizard-plan').click();
    await settle(fixture, 2);

    fixture.componentRef.setInput('id', 'pb-b');
    await settle(fixture);
    resolvePlan(testPlan());
    await settle(fixture);
    expect(el.querySelector('[data-testid="plan"]')).toBeNull();
    expect(q(el, 'wizard-next')).not.toBeNull();
    fixture.destroy();
  });
});
