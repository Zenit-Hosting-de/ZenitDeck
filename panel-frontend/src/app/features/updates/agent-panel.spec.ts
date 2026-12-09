import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { By } from '@angular/platform-browser';
import { create } from '@bufbuild/protobuf';
import { createRouterTransport } from '@connectrpc/connect';
import { ZDialog, ZToast } from 'zenit-ui';
import { CapabilitiesSchema } from '../../../gen/zenitdeck/agent/v1/agent_pb';
import {
  ServerSchema,
  ServerService,
  ServerStatus,
  type Server,
} from '../../../gen/zenitdeck/api/v1/server_pb';
import {
  JobEventKind,
  JobState,
  UpdateAgentsResponseSchema,
  UpdateService,
} from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { AgentPanel } from './agent-panel';
import { AgentUpdateFlow } from './agent-update-flow';
import { JobProgress } from './job-progress';
import { testEvent, testJob } from './testing';
import { TEXTE } from '../../i18n/texte';

const A = TEXTE.updates.agent;

function server(overrides: Partial<Omit<Server, '$typeName'>> = {}): Server {
  return create(ServerSchema, {
    id: 'srv-1',
    name: 'web-01',
    agentVersion: '0.1.0',
    status: ServerStatus.ONLINE,
    ...overrides,
  });
}

interface Setup {
  server?: Server;
  fleet?: string[];
  canWrite?: boolean;
  jobId?: string;
}

async function setup(options: Setup = {}) {
  const transport = createRouterTransport((router) => {
    router.service(ServerService, {
      listServers: () => ({
        servers: (options.fleet ?? ['0.1.0', '0.2.0']).map((v, i) =>
          server({ id: `f${i}`, agentVersion: v }),
        ),
      }),
    });
    router.service(UpdateService, {
      getJob: (req) => ({ job: testJob({ id: req.jobId, kind: 'updates.agent' }) }),
      async *watchJob(req) {
        yield testEvent(1, {
          jobId: req.jobId,
          kind: JobEventKind.STATE,
          state: JobState.SUCCEEDED,
          message: '',
        });
      },
    });
  });
  const flow = {
    run: vi.fn(async () =>
      create(UpdateAgentsResponseSchema, {
        version: '0.2.0',
        targets: [{ serverId: 'srv-1', serverName: 'web-01', jobId: options.jobId ?? '' }],
      }),
    ),
  };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: AgentUpdateFlow, useValue: flow },
      { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn() } },
      { provide: ZDialog, useValue: {} },
    ],
  });
  const fixture = TestBed.createComponent(AgentPanel);
  fixture.componentRef.setInput('server', options.server ?? server());
  fixture.componentRef.setInput('canWrite', options.canWrite ?? true);
  const changed = vi.fn();
  fixture.componentInstance.changed.subscribe(changed);
  await settle(fixture);
  return { fixture, el: fixture.nativeElement as HTMLElement, flow, changed };
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 3; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

const text = (el: HTMLElement, id: string) =>
  el.querySelector(`[data-testid="${id}"]`)?.textContent?.trim();

describe('AgentPanel', () => {
  it('shows the version and that a newer agent runs in the fleet', async () => {
    const { el } = await setup();
    expect(text(el, 'agent-version')).toBe('0.1.0');
    expect(text(el, 'agent-freshness')).toBe(A.neuer);
    expect(el.querySelector('[data-testid="agent-self-update-off"]')).toBeNull();
  });

  it('shows "current" for the newest agent and marks disabled self-updates', async () => {
    const { el } = await setup({
      server: server({
        agentVersion: '0.2.0',
        status: ServerStatus.OFFLINE,
        capabilities: create(CapabilitiesSchema, { selfUpdate: false }),
      }),
    });
    expect(text(el, 'agent-freshness')).toBe(A.aktuell);
    expect(text(el, 'agent-self-update-off')).toBe(A.selbstUpdateAus);
    expect(el.textContent).toContain(A.getrennt);
  });

  it('shows an unknown version without a freshness badge', async () => {
    const { el } = await setup({ server: server({ agentVersion: '' }) });
    expect(text(el, 'agent-version')).toBe(A.unbekannt);
    expect(el.querySelector('[data-testid="agent-freshness"]')).toBeNull();
  });

  it('hides the action for viewers', async () => {
    const { el } = await setup({ canWrite: false });
    expect(el.querySelector('[data-testid="action-agent-update"]')).toBeNull();
  });

  it('starts the update for the server and follows its job', async () => {
    const { fixture, el, flow, changed } = await setup({ jobId: 'job-a' });
    el.querySelector<HTMLButtonElement>('[data-testid="action-agent-update"]')!.click();
    await settle(fixture);
    expect(flow.run).toHaveBeenCalledWith([{ id: 'srv-1', name: 'web-01', version: '0.1.0' }]);
    expect(el.querySelector('[data-testid="job-progress"]')).not.toBeNull();
    fixture.debugElement
      .query(By.directive(JobProgress))
      .componentInstance.finished.emit(JobState.SUCCEEDED);
    expect(changed).toHaveBeenCalledWith(JobState.SUCCEEDED);
  });

  it('shows no progress when the server was skipped', async () => {
    const { fixture, el } = await setup();
    el.querySelector<HTMLButtonElement>('[data-testid="action-agent-update"]')!.click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="job-progress"]')).toBeNull();
  });
});
