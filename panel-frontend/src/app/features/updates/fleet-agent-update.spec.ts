import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { createRouterTransport } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { ServerSchema, ServerService } from '../../../gen/zenitdeck/api/v1/server_pb';
import { JobState, UpdateService } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { SessionStore } from '../../core/auth/session-store';
import { AgentUpdateDialog, type AgentUpdateChoice } from './agent-update-dialog';
import { FleetUpdates } from './fleet-updates';
import { testJob, testServerUpdates } from './testing';
import { DEFAULT_UPDATES_SETTINGS, UPDATES_SETTINGS } from './updates-settings';
import { TEXTE } from '../../i18n/texte';

const A = TEXTE.updates.agent;

/** Fleet overview: agent version column and the bulk agent update. */
async function setup(options: { role?: Role; choice?: AgentUpdateChoice } = {}) {
  const calls: Record<string, unknown>[] = [];
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = {
    confirm: vi.fn(() => of(true)),
    open: vi.fn(() => ({ closed: of(options.choice) })),
  };
  const transport = createRouterTransport((router) => {
    router.service(UpdateService, {
      listUpdates: () => ({
        servers: [
          testServerUpdates({ serverId: 'a', serverName: 'web-01', updates: [] }),
          testServerUpdates({ serverId: 'b', serverName: 'db-01', updates: [] }),
        ],
      }),
      updateAgents: (req) => {
        calls.push({ ids: req.serverIds, version: req.version });
        return {
          version: '0.2.0',
          targets: req.serverIds.map((id) => ({
            serverId: id,
            serverName: id === 'a' ? 'web-01' : 'db-01',
            currentVersion: '0.1.0',
            jobId: `job-${id}`,
          })),
        };
      },
      getJob: (req) => ({
        job: testJob({ id: req.jobId, kind: 'updates.agent', state: JobState.QUEUED }),
      }),
    });
    router.service(ServerService, {
      listServers: () => ({
        servers: [
          create(ServerSchema, { id: 'a', name: 'web-01', agentVersion: '0.1.0' }),
          create(ServerSchema, { id: 'b', name: 'db-01', agentVersion: '0.2.0' }),
        ],
      }),
    });
  });
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
      {
        provide: UPDATES_SETTINGS,
        useValue: {
          ...DEFAULT_UPDATES_SETTINGS,
          fleetRefreshMs: 0,
          agentUpdate: { ...DEFAULT_UPDATES_SETTINGS.agentUpdate, statusPollMs: 0 },
        },
      },
    ],
  });
  TestBed.inject(SessionStore).set(
    create(UserSchema, { username: 'ada', role: options.role ?? Role.OPERATOR }),
  );
  const fixture = TestBed.createComponent(FleetUpdates);
  await settle(fixture);
  return { fixture, el: fixture.nativeElement as HTMLElement, calls, toast, dialog };
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 3; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

const agentCell = (el: HTMLElement, name: string) =>
  [...el.querySelectorAll('[data-testid="fleet-row"]')]
    .find((r) => r.textContent?.includes(name))!
    .querySelector('[data-testid="fleet-agent"]')!.textContent!;

describe('FleetUpdates agent update', () => {
  it('shows the agent version and marks agents behind the fleet', async () => {
    const { el } = await setup();
    expect(agentCell(el, 'web-01')).toContain('0.1.0');
    expect(agentCell(el, 'web-01')).toContain(A.neuer);
    expect(agentCell(el, 'db-01')).toContain('0.2.0');
    expect(agentCell(el, 'db-01')).not.toContain(A.neuer);
  });

  it('needs a selection', async () => {
    const { el } = await setup();
    const button = el.querySelector<HTMLButtonElement>('[data-testid="action-agent-update"]')!;
    expect(button.disabled).toBe(true);
    expect(button.getAttribute('title')).toBe(A.auswahlNoetig);
  });

  it('updates the agents of the selected servers and lists the result', async () => {
    const { fixture, el, calls, dialog, toast } = await setup({
      choice: { version: '', allowDowngrade: false },
    });
    el.querySelector<HTMLInputElement>('input[aria-label="web-01 auswählen"]')!.click();
    await settle(fixture);
    const button = el.querySelector<HTMLButtonElement>('[data-testid="action-agent-update"]')!;
    expect(button.textContent).toContain(A.aktualisierenAuswahl(1));
    button.click();
    await settle(fixture);
    expect(dialog.open).toHaveBeenCalledWith(AgentUpdateDialog, {
      data: { servers: [{ id: 'a', name: 'web-01', version: '0.1.0' }] },
    });
    expect(calls).toEqual([{ ids: ['a'], version: '' }]);
    expect(toast.success).toHaveBeenCalledWith(A.gestartet(1, 0));
    const results = el.querySelector('[data-testid="agent-update-results"]')!;
    expect(results.textContent).toContain(A.ergebnis.titel('0.2.0'));
    expect(results.textContent).toContain(TEXTE.updates.auftragZustaende.wartend);
    // A single job opens its progress right away; the selection is cleared.
    expect(el.querySelector('[data-testid="job-progress"]')).not.toBeNull();
    expect(el.querySelector('[data-testid="fleet-selected"]')).toBeNull();
  });

  it('hides the action for viewers', async () => {
    const { el } = await setup({ role: Role.READONLY });
    expect(el.querySelector('[data-testid="action-agent-update"]')).toBeNull();
  });
});
