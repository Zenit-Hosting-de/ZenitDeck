import { signal } from '@angular/core';
import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError } from '@connectrpc/connect';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import {
  PlaybookRunSchema,
  PlaybookRunStatus,
  PlaybookStepStatus,
  type PlaybookRun,
} from '../../../gen/zenitdeck/api/v1/playbooks_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { Session } from '../../core/auth/session';
import { APP_SETTINGS, DEFAULT_APP_SETTINGS } from '../../core/settings/app-settings';
import { TEXTE } from '../../i18n/texte';
import { PlaybooksApi } from './playbooks-api';
import { PlaybookRunDetail, groupSteps } from './run-detail';
import { newCalls, playbooksTransport } from './testing';

const T = TEXTE.playbooks;
const L = T.lauf;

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

function makeRun(overrides: Partial<Omit<PlaybookRun, '$typeName' | '$unknown'>> = {}): PlaybookRun {
  const base = create(PlaybookRunSchema, {
    id: 'run-1',
    playbookName: 'server-haerten',
    status: PlaybookRunStatus.SUCCEEDED,
    paramsJson: '{"port":2222}',
    createdBy: 'alice',
    startedAt: timestampFromDate(new Date('2026-12-01T10:00:00Z')),
    finishedAt: timestampFromDate(new Date('2026-12-01T10:02:00Z')),
    rolloutId: 'ro-1',
    steps: [
      {
        serverId: 'srv-1',
        serverName: 'web-1',
        index: 0,
        stepId: 's1',
        name: 'Pakete installieren',
        kind: 'packages',
        status: PlaybookStepStatus.SUCCEEDED,
      },
      {
        serverId: 'srv-1',
        serverName: 'web-1',
        index: 1,
        stepId: 's2',
        name: 'Firewall setzen',
        kind: 'firewall',
        status: PlaybookStepStatus.FAILED_IGNORED,
        error: 'warning: rule already present',
      },
      {
        serverId: 'srv-2',
        serverName: 'web-2',
        index: 0,
        stepId: 's1',
        name: 'Pakete installieren',
        kind: 'packages',
        status: PlaybookStepStatus.SKIPPED,
        error: 'os_family mismatch',
      },
    ],
  });
  return { ...base, ...overrides };
}

function setup(role = Role.ADMIN) {
  const calls = newCalls();
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: playbooksTransport(calls) },
      { provide: Session, useValue: { user: signal({ role }) } },
      { provide: APP_SETTINGS, useValue: DEFAULT_APP_SETTINGS },
    ],
  });
  return { api: TestBed.inject(PlaybooksApi) };
}

describe('PlaybookRunDetail', () => {
  it('renders run facts, rollout link, timestamps, and grouped steps with German action kinds and statuses', async () => {
    const { api } = setup();
    const getRun = vi.spyOn(api, 'getRun').mockResolvedValue(makeRun());

    const fixture = TestBed.createComponent(PlaybookRunDetail);
    fixture.componentRef.setInput('id', 'run-1');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    expect(getRun).toHaveBeenCalledWith('run-1', expect.any(AbortSignal));
    expect(el.querySelector('h1')?.textContent).toContain(L.titel('server-haerten'));
    expect(q(el, 'run-status').textContent?.trim()).toBe(T.status.succeeded);
    expect(el.textContent).toContain('{"port":2222}');
    expect(el.textContent).toContain('alice');
    expect(el.querySelector('a[href="/rollouts/ro-1"]')).not.toBeNull();

    const rows = [...el.querySelectorAll('[data-testid="run-step"]')];
    expect(rows).toHaveLength(3);
    expect(rows[0].textContent).toContain('Pakete installieren');
    expect(rows[0].textContent).toContain(T.aktionArten['packages']);
    expect(rows[0].textContent).toContain(T.schrittStatus.succeeded);

    expect(rows[1].textContent).toContain(T.aktionArten['firewall']);
    expect(rows[1].textContent).toContain(T.schrittStatus.failedIgnored);
    expect(rows[1].textContent).toContain('warning: rule already present');

    expect(rows[2].textContent).toContain(T.schrittStatus.skipped);
    expect(rows[2].textContent).toContain('os_family mismatch');

    const tables = [...el.querySelectorAll('table')];
    expect(tables).toHaveLength(2);
  });

  it('uses dash fallbacks and omits rollout link when optional fields are missing', async () => {
    const { api } = setup();
    vi.spyOn(api, 'getRun').mockResolvedValue(
      makeRun({
        status: PlaybookRunStatus.ABORTED,
        createdBy: '',
        startedAt: undefined,
        finishedAt: undefined,
        rolloutId: '',
        steps: [],
      }),
    );

    const fixture = TestBed.createComponent(PlaybookRunDetail);
    fixture.componentRef.setInput('id', 'run-empty');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    expect(q(el, 'run-status').textContent?.trim()).toBe(T.status.aborted);
    expect(el.querySelector('a[href^="/rollouts/"]')).toBeNull();
    expect(el.querySelectorAll('[data-testid="run-step"]')).toHaveLength(0);
    const dashes = [...el.querySelectorAll('dd')].map((n) => n.textContent?.trim()).filter((t) => t === '–');
    expect(dashes.length).toBe(3);
  });

  it('shows a loading skeleton while the run request is pending', async () => {
    const { api } = setup();
    let resolveRun!: (value: PlaybookRun) => void;
    vi.spyOn(api, 'getRun').mockReturnValue(
      new Promise((resolve) => {
        resolveRun = resolve;
      }),
    );

    const fixture = TestBed.createComponent(PlaybookRunDetail);
    fixture.componentRef.setInput('id', 'run-slow');
    fixture.detectChanges();
    await Promise.resolve();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector(`[aria-label="${L.laedt}"]`)).not.toBeNull();

    resolveRun(makeRun({ id: 'run-slow' }));
    await settle(fixture);
    expect(el.querySelector(`[aria-label="${L.laedt}"]`)).toBeNull();
    expect(q(el, 'run-status').textContent?.trim()).toBe(T.status.succeeded);
  });

  it('renders error alert without ResourceValueError and recovers on reload', async () => {
    const { api } = setup();
    const getRun = vi
      .spyOn(api, 'getRun')
      .mockRejectedValueOnce(new ConnectError('run missing', Code.NotFound))
      .mockResolvedValueOnce(makeRun({ id: 'run-err', playbookName: 'recovered' }));

    const fixture = TestBed.createComponent(PlaybookRunDetail);
    fixture.componentRef.setInput('id', 'run-err');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    expect(el.textContent).toContain(L.ladeFehlerTitel);
    expect(el.textContent).toContain('run missing');
    expect(el.querySelector('[data-testid="run-status"]')).toBeNull();
    expect(el.querySelectorAll('[data-testid="run-step"]')).toHaveLength(0);

    const reloadBtn = [...el.querySelectorAll<HTMLButtonElement>('button')].find((b) =>
      b.textContent?.trim().includes(T.erneutLaden),
    );
    expect(reloadBtn).toBeDefined();
    reloadBtn!.click();
    await settle(fixture);

    expect(getRun).toHaveBeenCalledTimes(2);
    expect(el.textContent).not.toContain(L.ladeFehlerTitel);
    expect(el.querySelector('h1')?.textContent).toContain(L.titel('recovered'));
    expect(q(el, 'run-status').textContent?.trim()).toBe(T.status.succeeded);
  });

  it('reloads when the route id input changes', async () => {
    const { api } = setup();
    const getRun = vi.spyOn(api, 'getRun').mockImplementation((id) =>
      Promise.resolve(makeRun({ id, playbookName: `pb-${id}` })),
    );

    const fixture = TestBed.createComponent(PlaybookRunDetail);
    fixture.componentRef.setInput('id', 'run-a');
    await settle(fixture);
    expect(fixture.nativeElement.textContent).toContain('pb-run-a');

    fixture.componentRef.setInput('id', 'run-b');
    await settle(fixture);
    expect(fixture.nativeElement.textContent).toContain('pb-run-b');
    expect(getRun.mock.calls.map((c) => c[0])).toEqual(['run-a', 'run-b']);
  });

  it.each([Role.READONLY, Role.OPERATOR, Role.ADMIN])(
    'renders read-only without cancel or mutation actions for role %s',
    async (role) => {
      const { api } = setup(role);
      vi.spyOn(api, 'getRun').mockResolvedValue(makeRun({ status: PlaybookRunStatus.RUNNING }));

      const fixture = TestBed.createComponent(PlaybookRunDetail);
      fixture.componentRef.setInput('id', 'run-ro');
      await settle(fixture);
      const el = fixture.nativeElement as HTMLElement;

      expect(q(el, 'run-status').textContent?.trim()).toBe(T.status.running);
      expect(el.querySelectorAll('button')).toHaveLength(0);
      expect(el.querySelector('a[href="/playbooks"]')).not.toBeNull();
    },
  );

  it('groups empty and interleaved steps preserving first-seen server order', () => {
    expect(groupSteps([])).toEqual([]);
    const grouped = groupSteps([
      { serverId: 'b', serverName: 'web-b', index: 0 },
      { serverId: 'a', serverName: 'web-a', index: 0 },
      { serverId: 'b', serverName: 'web-b', index: 1 },
      { serverId: 'c', serverName: 'web-c', index: 0 },
    ] as never);
    expect(grouped.map((g) => [g.serverId, g.serverName, g.steps.map((s) => s.index)])).toEqual([
      ['b', 'web-b', [0, 1]],
      ['a', 'web-a', [0]],
      ['c', 'web-c', [0]],
    ]);
  });
});
