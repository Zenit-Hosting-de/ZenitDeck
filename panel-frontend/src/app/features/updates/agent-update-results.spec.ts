import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { ZDialog, ZToast } from 'zenit-ui';
import {
  JobEventKind,
  JobState,
  UpdateAgentsResponseSchema,
  UpdateService,
  type UpdateAgentsResponse,
} from '../../../gen/zenitdeck/api/v1/updates_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { formatPercent } from '../../core/format';
import { AgentUpdateResults, toAgentResultRows } from './agent-update-results';
import { testEvent, testJob } from './testing';
import { DEFAULT_UPDATES_SETTINGS, UPDATES_SETTINGS } from './updates-settings';
import { TEXTE } from '../../i18n/texte';

const R = TEXTE.updates.agent.ergebnis;
const Z = TEXTE.updates.auftragZustaende;

function response(jobs: string[]): UpdateAgentsResponse {
  return create(UpdateAgentsResponseSchema, {
    version: '0.3.0',
    targets: [
      ...jobs.map((id, i) => ({
        serverId: `s${i}`,
        serverName: `web-0${i}`,
        currentVersion: '0.2.0',
        jobId: id,
      })),
      { serverId: 'x', serverName: 'db-01', currentVersion: '', skippedReason: 'not connected' },
    ],
  });
}

describe('toAgentResultRows', () => {
  it('maps skipped servers, unknown and polled jobs', () => {
    const jobs = new Map([
      [
        'j1',
        testJob({ id: 'j1', state: JobState.RUNNING, lastMessage: 'downloading', percent: 40 }),
      ],
      ['j2', testJob({ id: 'j2', state: JobState.FAILED, error: 'signature mismatch' })],
    ]);
    const rows = toAgentResultRows(response(['j1', 'j2', 'j3']), jobs, 'de-DE');
    expect(rows.map((r) => [r.name, r.from, r.state.text, r.message])).toEqual([
      ['web-00', '0.2.0', Z.laeuft, `downloading · ${formatPercent(40, 'de-DE')}`],
      ['web-01', '0.2.0', Z.fehlgeschlagen, 'signature mismatch'],
      ['web-02', '0.2.0', Z.wartend, ''],
      ['db-01', TEXTE.updates.agent.unbekannt, R.uebersprungen, 'not connected'],
    ]);
  });

  it('falls back to serverId, omits percent on final jobs and formats lastMessage alone', () => {
    const res = create(UpdateAgentsResponseSchema, {
      version: '0.3.0',
      targets: [
        { serverId: 's1', serverName: '', currentVersion: '0.1.0', jobId: 'j1' },
        { serverId: 's2', serverName: 'app-02', currentVersion: '0.1.0', jobId: 'j2' },
        { serverId: 's3', serverName: 'app-03', currentVersion: '0.1.0', jobId: 'j3' },
      ],
    });
    const jobs = new Map([
      ['j1', testJob({ id: 'j1', state: JobState.SUCCEEDED, lastMessage: 'done', percent: 100 })],
      ['j2', testJob({ id: 'j2', state: JobState.RUNNING, lastMessage: 'checking', percent: -1 })],
      [
        'j3',
        testJob({
          id: 'j3',
          state: JobState.QUEUED,
          runAt: timestampFromDate(new Date(Date.now() + 3_600_000)),
        }),
      ],
    ]);
    const rows = toAgentResultRows(res, jobs, 'de-DE');
    expect(rows.map((r) => [r.name, r.state.text, r.message])).toEqual([
      ['s1', Z.erfolgreich, 'done'],
      ['app-02', Z.laeuft, 'checking'],
      ['app-03', Z.geplant, ''],
    ]);
  });
});

async function setup(
  res: UpdateAgentsResponse,
  statusPollMs = 0,
  options: { failGetJob?: boolean } = {},
) {
  const states = new Map<string, JobState>();
  let failGetJob = options.failGetJob ?? false;
  let getJobCalls = 0;
  const transport = createRouterTransport((router) =>
    router.service(UpdateService, {
      getJob: (req) => {
        getJobCalls++;
        if (failGetJob) {
          throw new ConnectError('down', Code.Unavailable);
        }
        return {
          job: testJob({
            id: req.jobId,
            kind: 'updates.agent',
            state: states.get(req.jobId) ?? JobState.RUNNING,
          }),
        };
      },
      async *watchJob(req) {
        yield testEvent(1, { jobId: req.jobId, kind: JobEventKind.LOG, message: 'restarting' });
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: ZToast, useValue: { success: vi.fn(), error: vi.fn() } },
      { provide: ZDialog, useValue: {} },
      {
        provide: UPDATES_SETTINGS,
        useValue: {
          ...DEFAULT_UPDATES_SETTINGS,
          agentUpdate: { ...DEFAULT_UPDATES_SETTINGS.agentUpdate, statusPollMs },
          jobs: { ...DEFAULT_UPDATES_SETTINGS.jobs, watchBackoffInitialMs: 60_000 },
        },
      },
    ],
  });
  const fixture = TestBed.createComponent(AgentUpdateResults);
  fixture.componentRef.setInput('result', res);
  await settle(fixture);
  const finished = vi.fn();
  fixture.componentInstance.finished.subscribe(finished);
  return {
    fixture,
    el: fixture.nativeElement as HTMLElement,
    states,
    finished,
    getJobCalls: () => getJobCalls,
    setFailGetJob: (v: boolean) => (failGetJob = v),
  };
}

async function settle(fixture: ComponentFixture<unknown>): Promise<void> {
  for (let i = 0; i < 3; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

describe('AgentUpdateResults', () => {
  it('lists every server and opens the progress of a single job right away', async () => {
    const { el } = await setup(response(['j1']));
    expect(el.querySelector('h2')?.textContent).toContain(R.titel('0.3.0'));
    const rows = el.querySelectorAll('[data-testid="agent-result-row"]');
    expect(rows).toHaveLength(2);
    expect(rows[0].textContent).toContain(Z.laeuft);
    expect(rows[1].textContent).toContain(R.uebersprungen);
    expect(rows[1].textContent).toContain('not connected');
    expect(rows[1].querySelector('button')).toBeNull();
    expect(el.querySelector('[data-testid="job-progress"]')).not.toBeNull();
  });

  it('opens the progress of the chosen job and reports when all jobs ended', async () => {
    const { fixture, el, states, finished } = await setup(response(['j1', 'j2']));
    expect(el.querySelector('[data-testid="job-progress"]')).toBeNull();
    el.querySelector<HTMLButtonElement>(`button[aria-label="${R.anzeigen('web-01')}"]`)!.click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="job-progress"]')).not.toBeNull();
    expect(finished).not.toHaveBeenCalled();

    states.set('j1', JobState.SUCCEEDED);
    states.set('j2', JobState.FAILED);
    await fixture.componentInstance.poll();
    await settle(fixture);
    const rows = el.querySelectorAll('[data-testid="agent-result-row"]');
    expect(rows[0].textContent).toContain(Z.erfolgreich);
    expect(rows[1].textContent).toContain(Z.fehlgeschlagen);
    expect(finished).toHaveBeenCalledTimes(1);
  });

  it('loads the jobs of a new result that arrives while a poll runs', async () => {
    const { fixture, el } = await setup(response(['j1']));
    const pending = fixture.componentInstance.poll();
    fixture.componentRef.setInput('result', response(['j3', 'j4']));
    fixture.detectChanges();
    await pending;
    await settle(fixture);
    const rows = el.querySelectorAll('[data-testid="agent-result-row"]');
    expect(rows).toHaveLength(3);
    expect(rows[0].textContent).toContain(Z.laeuft);
    expect(rows[1].textContent).toContain(Z.laeuft);
  });

  it('pauses status polling while hidden and polls immediately when visible', async () => {
    let visibilityState: DocumentVisibilityState = 'visible';
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => visibilityState,
    });
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    try {
      const { fixture, getJobCalls } = await setup(response(['j1', 'j2']), 1000);
      expect(getJobCalls()).toBe(2);

      await vi.advanceTimersByTimeAsync(1000);
      await settle(fixture);
      expect(getJobCalls()).toBe(4);

      visibilityState = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.advanceTimersByTimeAsync(5000);
      await settle(fixture);
      expect(getJobCalls()).toBe(4);

      visibilityState = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      await settle(fixture);
      expect(getJobCalls()).toBe(6);

      fixture.destroy();
      await vi.advanceTimersByTimeAsync(2000);
      visibilityState = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      visibilityState = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      expect(getJobCalls()).toBe(6);
    } finally {
      vi.useRealTimers();
      if (descriptor) {
        Object.defineProperty(document, 'visibilityState', descriptor);
      } else {
        delete (document as { visibilityState?: DocumentVisibilityState }).visibilityState;
      }
    }
  });

  it('keeps the last known job state when polling fails and emits closed', async () => {
    const { fixture, el, setFailGetJob } = await setup(response(['j1']));
    const closed = vi.fn();
    fixture.componentInstance.closed.subscribe(closed);
    setFailGetJob(true);
    await fixture.componentInstance.poll();
    await settle(fixture);
    expect(el.querySelector('[data-testid="agent-result-row"]')?.textContent).toContain(Z.laeuft);

    el.querySelector<HTMLButtonElement>(`button[aria-label="${R.schliessen}"]`)!.click();
    expect(closed).toHaveBeenCalledTimes(1);
  });

  it('does not poll or emit finished when every target was skipped', async () => {
    const { getJobCalls, finished } = await setup(response([]));
    expect(getJobCalls()).toBe(0);
    expect(finished).not.toHaveBeenCalled();
  });
});
