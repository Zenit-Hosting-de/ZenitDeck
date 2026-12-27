import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { Router, provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { UpdateService } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { StartRolloutDialog } from '../rollouts/start-rollout-dialog';
import { testRollout } from '../rollouts/testing';
import { AgentUpdateFlow } from './agent-update-flow';
import { FleetUpdates } from './fleet-updates';
import { DEFAULT_UPDATES_SETTINGS, UPDATES_SETTINGS } from './updates-settings';
import { testServerUpdates } from './testing';
import { TEXTE } from '../../i18n/texte';

const F = TEXTE.updates.flotte;
const SERVERS = [
  testServerUpdates({
    serverId: 'a',
    serverName: 'web-01',
    securityCount: 2,
    totalCount: 5,
    updates: [],
  }),
  testServerUpdates({
    serverId: 'b',
    serverName: 'db-01',
    securityCount: 0,
    totalCount: 1,
    rebootRequired: true,
    updates: [],
  }),
  testServerUpdates({
    serverId: 'c',
    serverName: 'mail-01',
    securityCount: 0,
    totalCount: 0,
    refreshError: 'apt failed',
    updates: [],
  }),
];

async function setup(
  options: {
    role?: Role;
    failRefresh?: string[];
    failList?: boolean;
    empty?: boolean;
    fleetRefreshMs?: number;
  } = {},
) {
  const calls: Record<string, unknown>[] = [];
  let failList = options.failList ?? false;
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = {
    confirm: vi.fn(() => of(true)),
    open: vi.fn(() => ({ closed: of(testRollout({ id: 'ro-7', name: 'Patchday' }) as unknown) })),
  };
  const agentFlow = { run: vi.fn(async () => undefined) };
  const transport = createRouterTransport((router) =>
    router.service(UpdateService, {
      listUpdates: (req) => {
        calls.push({ labels: req.labels, summary: req.summaryOnly });
        if (failList) {
          throw new ConnectError('down', Code.Unavailable);
        }
        if (options.empty) {
          return { servers: [] };
        }
        return { servers: req.labels['env'] === 'dev' ? [SERVERS[1]] : SERVERS };
      },
      refreshUpdates: (req) => {
        calls.push({ refresh: req.serverId });
        if (options.failRefresh?.includes(req.serverId)) {
          throw new ConnectError('agent offline', Code.Unavailable);
        }
        return { jobId: `job-${req.serverId}` };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
      { provide: AgentUpdateFlow, useValue: agentFlow },
      {
        provide: UPDATES_SETTINGS,
        useValue: { ...DEFAULT_UPDATES_SETTINGS, fleetRefreshMs: options.fleetRefreshMs ?? 0 },
      },
    ],
  });
  TestBed.inject(SessionStore).set(
    create(UserSchema, { username: 'ada', role: options.role ?? Role.OPERATOR }),
  );
  const navigate = vi.spyOn(TestBed.inject(Router), 'navigate').mockResolvedValue(true);
  const fixture = TestBed.createComponent(FleetUpdates);
  await settle(fixture);
  return {
    fixture,
    el: fixture.nativeElement as HTMLElement,
    calls,
    toast,
    dialog,
    agentFlow,
    navigate,
    recoverList: () => (failList = false),
  };
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 3; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

const names = (el: HTMLElement) =>
  [...el.querySelectorAll('[data-testid="fleet-row"] a')].map((a) => a.textContent?.trim());

describe('FleetUpdates', () => {
  it('lists servers, security first, with summary', async () => {
    const { el, calls } = await setup();
    expect(names(el)).toEqual(['web-01', 'db-01', 'mail-01']);
    expect(el.textContent).toContain(F.untertitel(3, 1, 1));
    expect(el.textContent).toContain(F.abfrageFehler);
    expect(calls[0]).toEqual({ labels: {}, summary: true });
  });

  it('filters by view', async () => {
    const { fixture, el } = await setup();
    [...el.querySelectorAll('button')]
      .find((b) => b.textContent?.trim() === F.ansicht.neustart)!
      .click();
    await settle(fixture);
    expect(names(el)).toEqual(['db-01']);
    expect(el.querySelector('[data-testid="fleet-count"]')?.textContent).toContain(
      '1 von 3 Servern',
    );
  });

  it('sends a label filter to the panel', async () => {
    const { fixture, el, calls } = await setup();
    const input = el.querySelector<HTMLInputElement>('#fleet-updates-filter')!;
    input.value = 'env=dev';
    input.dispatchEvent(new Event('input'));
    await new Promise((r) => setTimeout(r, 350));
    await settle(fixture);
    expect(calls).toContainEqual({ labels: { env: 'dev' }, summary: true });
    expect(names(el)).toEqual(['db-01']);
  });

  it('refreshes the selected servers', async () => {
    const { fixture, el, calls, toast, dialog } = await setup();
    el.querySelector<HTMLInputElement>('input[aria-label="db-01 auswählen"]')!.click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="fleet-selected"]')?.textContent).toContain(
      '1 Server ausgewählt',
    );
    await (fixture.componentInstance as FleetUpdates).bulkRefresh();
    expect(dialog.confirm).toHaveBeenCalledWith(
      expect.objectContaining({ title: F.aktualisierenBestaetigenTitel(1) }),
    );
    expect(calls.filter((c) => 'refresh' in c)).toEqual([{ refresh: 'b' }]);
    expect(toast.success).toHaveBeenCalledWith(F.aktualisierenErgebnis(1, 0));
  });

  it('refreshes all visible servers and reports failures', async () => {
    const { fixture, calls, toast } = await setup({ failRefresh: ['c'] });
    await (fixture.componentInstance as FleetUpdates).bulkRefresh();
    expect(calls.filter((c) => 'refresh' in c).map((c) => c['refresh'])).toEqual(['a', 'b', 'c']);
    expect(toast.error).toHaveBeenCalledWith(
      `${F.aktualisierenErgebnis(2, 1)} ${TEXTE.updates.fehler.offline}`,
      { title: F.aktualisierenFehlerTitel },
    );
  });

  it('starts a rollout for the selected servers and opens it', async () => {
    const { fixture, el, dialog, toast, navigate } = await setup({ role: Role.ADMIN });
    el.querySelector<HTMLInputElement>('input[aria-label="db-01 auswählen"]')!.click();
    await settle(fixture);
    el.querySelector<HTMLButtonElement>('[data-testid="start-rollout"]')!.click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(StartRolloutDialog, {
      data: {
        servers: [
          { id: 'a', name: 'web-01' },
          { id: 'b', name: 'db-01' },
          { id: 'c', name: 'mail-01' },
        ],
        selectedServerIds: ['b'],
        canReboot: true,
      },
    });
    expect(toast.success).toHaveBeenCalledWith(TEXTE.rollouts.start.gestartet('Patchday'));
    expect(navigate).toHaveBeenCalledWith(['/rollouts', 'ro-7']);
  });

  it('preselects all visible servers without a selection; operators cannot reboot', async () => {
    const { fixture, dialog, navigate } = await setup();
    await (fixture.componentInstance as FleetUpdates).startRollout();
    expect(navigate).toHaveBeenCalledWith(['/rollouts', 'ro-7']);
    expect(dialog.open).toHaveBeenCalledWith(
      StartRolloutDialog,
      expect.objectContaining({
        data: expect.objectContaining({ selectedServerIds: ['a', 'b', 'c'], canReboot: false }),
      }),
    );
  });

  it('hides bulk actions for viewers', async () => {
    const { el } = await setup({ role: Role.READONLY });
    expect(el.querySelector('z-checkbox')).toBeNull();
    expect(el.querySelector('z-page-header button')).toBeNull();
  });

  it('pauses fleet polling while hidden and refreshes immediately when visible', async () => {
    let visibilityState: DocumentVisibilityState = 'visible';
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => visibilityState,
    });
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    try {
      const { fixture, calls } = await setup({ fleetRefreshMs: 1000 });
      const listCalls = () => calls.filter((c) => 'labels' in c).length;
      expect(listCalls()).toBe(1);

      await vi.advanceTimersByTimeAsync(1000);
      await settle(fixture);
      expect(listCalls()).toBe(2);

      visibilityState = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.advanceTimersByTimeAsync(5000);
      await settle(fixture);
      expect(listCalls()).toBe(2);

      visibilityState = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      await settle(fixture);
      expect(listCalls()).toBe(3);

      fixture.destroy();
      await vi.advanceTimersByTimeAsync(2000);
      visibilityState = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      visibilityState = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      expect(listCalls()).toBe(3);
    } finally {
      vi.useRealTimers();
      if (descriptor) {
        Object.defineProperty(document, 'visibilityState', descriptor);
      } else {
        delete (document as { visibilityState?: DocumentVisibilityState }).visibilityState;
      }
    }
  });

  it('shows validation error on invalid label filter and keeps the last valid selector', async () => {
    const { fixture, el, calls } = await setup();
    const input = el.querySelector<HTMLInputElement>('#fleet-updates-filter')!;
    input.value = 'env=dev';
    input.dispatchEvent(new Event('input'));
    await new Promise((r) => setTimeout(r, 350));
    await settle(fixture);
    const countAfterValid = calls.filter((c) => 'labels' in c).length;

    input.value = 'not-a-selector';
    input.dispatchEvent(new Event('input'));
    input.dispatchEvent(new Event('blur'));
    await new Promise((r) => setTimeout(r, 350));
    await settle(fixture);
    expect(el.textContent).toContain(F.filterUngueltig('not-a-selector'));
    expect(calls.filter((c) => 'labels' in c).length).toBe(countAfterValid);
    expect(names(el)).toEqual(['db-01']);
  });

  it('shows load error retry and empty state', async () => {
    const err = await setup({ failList: true });
    expect(err.el.textContent).toContain(F.ladeFehlerTitel);
    err.recoverList();
    [...err.el.querySelectorAll('button')]
      .find((b) => b.textContent?.trim() === F.neuLaden && b.hasAttribute('zalertaction'))!
      .click();
    await settle(err.fixture);
    expect(names(err.el)).toEqual(['web-01', 'db-01', 'mail-01']);
    err.fixture.destroy();
    TestBed.resetTestingModule();

    const empty = await setup({ empty: true });
    expect(empty.el.textContent).toContain(F.leerTitel);
  });

  it('supports select-all, skips declined bulkRefresh and keeps selection if agent update is dismissed', async () => {
    const { fixture, el, calls, dialog, agentFlow, navigate, toast } = await setup();
    el.querySelector<HTMLInputElement>(`input[aria-label="${F.alleAuswaehlen}"]`)!.click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="fleet-selected"]')?.textContent).toContain(
      '3 Server ausgewählt',
    );

    dialog.confirm.mockReturnValueOnce(of(false));
    await fixture.componentInstance.bulkRefresh();
    expect(calls.some((c) => 'refresh' in c)).toBe(false);

    await fixture.componentInstance.updateAgents();
    expect(agentFlow.run).toHaveBeenCalledTimes(1);
    expect(el.querySelector('[data-testid="fleet-selected"]')?.textContent).toContain(
      '3 Server ausgewählt',
    );

    dialog.open.mockReturnValueOnce({ closed: of(undefined) });
    await fixture.componentInstance.startRollout();
    expect(navigate).not.toHaveBeenCalled();
    expect(toast.success).not.toHaveBeenCalled();

    el.querySelector<HTMLInputElement>(`input[aria-label="${F.alleAuswaehlen}"]`)!.click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="fleet-selected"]')).toBeNull();
  });
});
