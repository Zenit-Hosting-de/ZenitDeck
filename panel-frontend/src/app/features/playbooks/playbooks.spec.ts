import { signal } from '@angular/core';
import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Code, ConnectError } from '@connectrpc/connect';
import { of } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { PlaybookRunSchema, PlaybookRunStatus } from '../../../gen/zenitdeck/api/v1/playbooks_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { Session } from '../../core/auth/session';
import { PlaybookEditor } from './playbook-editor';
import { PlaybooksApi } from './playbooks-api';
import { PlaybooksPage } from './playbooks-page';
import { PLAYBOOKS_SETTINGS, DEFAULT_PLAYBOOKS_SETTINGS } from './playbooks-settings';
import { PlaybookRunDetail, groupSteps } from './run-detail';
import { PlaybookRunWizard } from './run-wizard';
import { TEST_DEFINITION, newCalls, playbooksTransport, testPlaybook } from './testing';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.playbooks;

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

function setup(role: Role | null = Role.ADMIN, runsRefreshMs = 0) {
  const calls = newCalls();
  const toast = { success: vi.fn(), error: vi.fn() };
  const dialog = { confirm: vi.fn(() => of(true)), open: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: CONNECT_TRANSPORT, useValue: playbooksTransport(calls) },
      { provide: ZToast, useValue: toast },
      { provide: ZDialog, useValue: dialog },
      { provide: Session, useValue: { user: signal(role === null ? undefined : { role }) } },
      { provide: PLAYBOOKS_SETTINGS, useValue: { ...DEFAULT_PLAYBOOKS_SETTINGS, runsRefreshMs } },
    ],
  });
  return { calls, toast, dialog };
}

describe('PlaybooksPage', () => {
  it('lists built-in first with badge and the run history', async () => {
    setup();
    const fixture = TestBed.createComponent(PlaybooksPage);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    const titles = [...el.querySelectorAll('[data-testid="playbook-title"]')].map((n) => n.textContent?.trim());
    expect(titles).toEqual(['Server härten', 'Demo']);
    expect(el.querySelectorAll('[data-testid="builtin-badge"]').length).toBe(1);
    expect(el.querySelectorAll('[data-testid="run-row"]').length).toBe(1);
    // Built-ins cannot be deleted.
    expect(el.querySelectorAll('[data-testid="playbook-delete"]').length).toBe(1);
  });

  it('deletes after confirmation', async () => {
    const { calls, toast } = setup();
    const fixture = TestBed.createComponent(PlaybooksPage);
    await settle(fixture);
    q<HTMLButtonElement>(fixture.nativeElement, 'playbook-delete').click();
    await settle(fixture);
    expect(calls.deletes).toEqual(['pb-1']);
    expect(toast.success).toHaveBeenCalledWith(T.geloescht('Demo'));
  });

  it('hides run and changes for readonly', async () => {
    setup(Role.READONLY);
    const fixture = TestBed.createComponent(PlaybooksPage);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('[data-testid="playbook-run"]')).toBeNull();
    expect(el.querySelector('[data-testid="playbook-new"]')).toBeNull();
    expect(el.querySelector('[data-testid="playbook-delete"]')).toBeNull();
  });

  it('allows operator to run playbooks while keeping edit/view read-only without create or delete', async () => {
    setup(Role.OPERATOR);
    const fixture = TestBed.createComponent(PlaybooksPage);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelectorAll('[data-testid="playbook-run"]')).toHaveLength(2);
    expect(el.querySelector('[data-testid="playbook-new"]')).toBeNull();
    expect(el.querySelector('[data-testid="playbook-delete"]')).toBeNull();
    expect(el.querySelector(`a[aria-label="${T.ansehen('Demo')}"]`)).not.toBeNull();
    expect(el.querySelector(`a[aria-label="${T.bearbeiten('Demo')}"]`)).toBeNull();
  });

  it('treats missing session user as readonly', async () => {
    setup(null);
    const fixture = TestBed.createComponent(PlaybooksPage);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('[data-testid="playbook-run"]')).toBeNull();
    expect(el.querySelector('[data-testid="playbook-new"]')).toBeNull();
    expect(el.querySelector('[data-testid="playbook-delete"]')).toBeNull();
  });

  it('does not delete when confirmation is declined and toasts errors when delete fails', async () => {
    const { calls, dialog, toast } = setup(Role.ADMIN);
    dialog.confirm.mockReturnValueOnce(of(false));
    const api = TestBed.inject(PlaybooksApi);
    const deleteSpy = vi.spyOn(api, 'deletePlaybook');

    const fixture = TestBed.createComponent(PlaybooksPage);
    await settle(fixture);
    q<HTMLButtonElement>(fixture.nativeElement, 'playbook-delete').click();
    await settle(fixture);
    expect(deleteSpy).not.toHaveBeenCalled();
    expect(calls.deletes).toEqual([]);
    expect(toast.success).not.toHaveBeenCalled();

    deleteSpy.mockRejectedValueOnce(new ConnectError('cannot delete', Code.FailedPrecondition));
    q<HTMLButtonElement>(fixture.nativeElement, 'playbook-delete').click();
    await settle(fixture);
    expect(toast.error).toHaveBeenCalledTimes(1);
    expect(toast.success).not.toHaveBeenCalled();
  });

  it('shows empty states and retries playbooks on load error', async () => {
    setup(Role.ADMIN);
    const api = TestBed.inject(PlaybooksApi);
    vi.spyOn(api, 'listPlaybooks')
      .mockRejectedValueOnce(new ConnectError('panel offline', Code.Unavailable))
      .mockResolvedValueOnce({
        playbooks: [testPlaybook({ id: 'pb-b', builtin: true, title: 'Nur Builtin' })],
        schemaJson: '{}',
      });
    vi.spyOn(api, 'listRuns').mockResolvedValueOnce([]);

    const fixture = TestBed.createComponent(PlaybooksPage);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(el.textContent).toContain(T.ladeFehlerTitel);
    expect(el.textContent).toContain(T.verlauf.leerTitel);

    const retry = [...el.querySelectorAll<HTMLButtonElement>('button')].find((b) =>
      b.textContent?.includes(T.erneutLaden),
    );
    retry!.click();
    await settle(fixture);
    expect(el.textContent).toContain(T.leerTitel);
    expect(el.querySelectorAll('[data-testid="playbook-title"]')).toHaveLength(1);
  });

  it('falls back to createdAt or dash for run history timestamps', async () => {
    setup(Role.ADMIN);
    const api = TestBed.inject(PlaybooksApi);
    vi.spyOn(api, 'listRuns').mockResolvedValueOnce([
      create(PlaybookRunSchema, {
        id: 'r1',
        playbookName: 'demo-created',
        status: PlaybookRunStatus.RUNNING,
        createdAt: timestampFromDate(new Date('2026-12-01T08:00:00Z')),
      }),
      create(PlaybookRunSchema, {
        id: 'r2',
        playbookName: 'demo-empty-ts',
        status: PlaybookRunStatus.EXPIRED,
      }),
    ]);

    const fixture = TestBed.createComponent(PlaybooksPage);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    const rows = [...el.querySelectorAll<HTMLTableRowElement>('[data-testid="run-row"]')];
    expect(rows).toHaveLength(2);
    expect(rows[0].cells[3].textContent?.trim()).not.toBe('–');
    expect(rows[0].cells[3].textContent?.trim()).not.toBe('');
    expect(rows[1].cells[3].textContent?.trim()).toBe('–');
  });

  it('pauses run history polling while hidden, refreshes on visible, and stops on destroy', async () => {
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    let state: DocumentVisibilityState = 'visible';
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => state });
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] });
    try {
      setup(Role.ADMIN, 5000);
      const api = TestBed.inject(PlaybooksApi);
      const listRuns = vi.spyOn(api, 'listRuns');
      const fixture = TestBed.createComponent(PlaybooksPage);
      await settle(fixture);
      expect(listRuns).toHaveBeenCalledTimes(1);

      vi.advanceTimersByTime(5000);
      await settle(fixture);
      expect(listRuns).toHaveBeenCalledTimes(2);

      state = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      vi.advanceTimersByTime(10_000);
      await settle(fixture);
      expect(listRuns).toHaveBeenCalledTimes(2);

      state = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      await settle(fixture);
      expect(listRuns).toHaveBeenCalledTimes(3);

      fixture.destroy();
      vi.advanceTimersByTime(10_000);
      state = 'hidden';
      document.dispatchEvent(new Event('visibilitychange'));
      state = 'visible';
      document.dispatchEvent(new Event('visibilitychange'));
      expect(listRuns).toHaveBeenCalledTimes(3);
    } finally {
      vi.useRealTimers();
      if (descriptor) {
        Object.defineProperty(document, 'visibilityState', descriptor);
      } else {
        delete (document as { visibilityState?: DocumentVisibilityState }).visibilityState;
      }
    }
  });
});

describe('PlaybookEditor', () => {
  it('builds a definition with the form and creates it', async () => {
    const { calls } = setup();
    const fixture = TestBed.createComponent(PlaybookEditor);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    const set = (testid: string, v: string) => {
      const input = q<HTMLInputElement>(el, testid);
      input.value = v;
      input.dispatchEvent(new Event('input'));
      input.dispatchEvent(new Event('change'));
    };
    set('def-name', 'web-restart');
    set('def-title', 'Web neu starten');
    set('step-name', 'Neustart');
    set('field-unit', 'nginx.service');
    fixture.detectChanges();
    q<HTMLButtonElement>(el, 'editor-save').click();
    await settle(fixture);
    expect(calls.creates.length).toBe(1);
    const def = JSON.parse(calls.creates[0].definitionJson);
    expect(def).toEqual({
      name: 'web-restart',
      title: 'Web neu starten',
      steps: [{ id: 'schritt-1', name: 'Neustart', kind: 'service', action: { unit: 'nginx.service', operation: 'restart' } }],
    });
  });

  it('shows built-ins read-only with copy', async () => {
    setup();
    const fixture = TestBed.createComponent(PlaybookEditor);
    fixture.componentRef.setInput('id', 'pb-b');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('[data-testid="editor-save"]')).toBeNull();
    q<HTMLButtonElement>(el, 'editor-copy').click();
    await settle(fixture);
    expect(q<HTMLInputElement>(el, 'def-name').value).toBe('demo-kopie');
    expect(el.querySelector('[data-testid="editor-save"]')).not.toBeNull();
  });

  it('ignores a stale playbook response after the route id changes and resets for new', async () => {
    setup();
    const api = TestBed.inject(PlaybooksApi);
    const firstDef = JSON.stringify({ ...JSON.parse(TEST_DEFINITION), name: 'first', title: 'Erstes' });
    const secondDef = JSON.stringify({ ...JSON.parse(TEST_DEFINITION), name: 'second', title: 'Zweites' });
    let resolveFirst!: (value: ReturnType<typeof testPlaybook>) => void;
    vi.spyOn(api, 'getPlaybook').mockImplementation((id) => {
      if (id === 'pb-1') {
        return new Promise((resolve) => {
          resolveFirst = resolve;
        });
      }
      return Promise.resolve(testPlaybook({ id: 'pb-b', name: 'second', title: 'Zweites', definitionJson: secondDef }));
    });

    const fixture = TestBed.createComponent(PlaybookEditor);
    fixture.componentRef.setInput('id', 'pb-1');
    await settle(fixture, 2);
    fixture.componentRef.setInput('id', 'pb-b');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(q<HTMLInputElement>(el, 'def-title').value).toBe('Zweites');

    resolveFirst(testPlaybook({ id: 'pb-1', name: 'first', title: 'Erstes', definitionJson: firstDef }));
    await settle(fixture);
    expect(q<HTMLInputElement>(el, 'def-title').value).toBe('Zweites');

    fixture.componentRef.setInput('id', '');
    await settle(fixture);
    expect(q<HTMLInputElement>(el, 'def-title').value).toBe('');
    expect(el.querySelector('[data-testid="editor-save"]')).not.toBeNull();
  });
});

describe('PlaybookRunWizard', () => {
  it('validates parameters, plans, confirms and starts', async () => {
    const { calls } = setup(Role.OPERATOR);
    const fixture = TestBed.createComponent(PlaybookRunWizard);
    fixture.componentRef.setInput('id', 'pb-1');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    const port = q<HTMLInputElement>(el, 'param-port');
    port.value = '0';
    port.dispatchEvent(new Event('input'));
    q<HTMLButtonElement>(el, 'wizard-next').click();
    await settle(fixture);
    expect(el.textContent).toContain(T.wizard.fehler.min(1));
    port.value = '2222';
    port.dispatchEvent(new Event('input'));
    q<HTMLButtonElement>(el, 'wizard-next').click();
    await settle(fixture);

    // Target: no server selected yet.
    q<HTMLButtonElement>(el, 'wizard-plan').click();
    await settle(fixture);
    expect(calls.plans.length).toBe(0);
    q<HTMLElement>(el, 'server-web-1').querySelector('input')!.click();
    await settle(fixture);
    q<HTMLButtonElement>(el, 'wizard-plan').click();
    await settle(fixture);
    expect(calls.plans.length).toBe(1);
    expect(JSON.parse(calls.plans[0].paramsJson).port).toBe(2222);
    expect(calls.plans[0].target?.target.case).toBe('servers');
    expect(el.querySelectorAll('[data-testid="plan-server"]').length).toBe(2);

    q<HTMLButtonElement>(el, 'wizard-next').click();
    await settle(fixture);
    q<HTMLButtonElement>(el, 'wizard-start').click();
    await settle(fixture);
    expect(calls.runs.length).toBe(0); // destructive: name missing
    const confirm = q<HTMLInputElement>(el, 'confirm-name');
    confirm.value = 'demo';
    confirm.dispatchEvent(new Event('input'));
    q<HTMLButtonElement>(el, 'wizard-start').click();
    await settle(fixture);
    expect(calls.runs.length).toBe(1);
    expect(calls.runs[0].confirmName).toBe('demo');
    expect(el.querySelector('[data-testid="progress"]')).not.toBeNull();
    fixture.destroy();
  });

  it('asks for a fresh second factor when the plan changes users or sudo', async () => {
    const { calls, dialog } = setup(Role.ADMIN);
    dialog.open.mockReturnValue({ closed: of(true) });
    calls.runErrors.push(
      new ConnectError(
        'playbooks: permission denied: steps of kind [user sudo] require a fresh second factor: verify your TOTP code again',
        Code.PermissionDenied,
      ),
    );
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
    const confirm = q<HTMLInputElement>(el, 'confirm-name');
    confirm.value = 'demo';
    confirm.dispatchEvent(new Event('input'));
    q<HTMLButtonElement>(el, 'wizard-start').click();
    await settle(fixture, 10);
    expect(dialog.open).toHaveBeenCalledTimes(1);
    expect(calls.runs.length).toBe(2);
    expect(el.querySelector('[data-testid="progress"]')).not.toBeNull();
    fixture.destroy();
  });

  it('ignores a stale load response after the route id changes', async () => {
    setup(Role.OPERATOR);
    const api = TestBed.inject(PlaybooksApi);
    let resolveFirst!: (value: ReturnType<typeof testPlaybook>) => void;
    vi.spyOn(api, 'getPlaybook').mockImplementation((id) => {
      if (id === 'pb-1') {
        return new Promise((resolve) => {
          resolveFirst = resolve;
        });
      }
      return Promise.resolve(testPlaybook({ id: 'pb-b', title: 'Zweites' }));
    });

    const fixture = TestBed.createComponent(PlaybookRunWizard);
    fixture.componentRef.setInput('id', 'pb-1');
    await settle(fixture, 2);
    fixture.componentRef.setInput('id', 'pb-b');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('h1')?.textContent).toContain('Zweites');

    resolveFirst(testPlaybook({ id: 'pb-1', title: 'Erstes' }));
    await settle(fixture);
    expect(el.querySelector('h1')?.textContent).toContain('Zweites');
    fixture.destroy();
  });
});

describe('PlaybookRunDetail', () => {
  it('shows the steps per server', async () => {
    setup();
    const fixture = TestBed.createComponent(PlaybookRunDetail);
    fixture.componentRef.setInput('id', 'run-1');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(q(el, 'run-status').textContent?.trim()).toBe(T.status.failed);
    expect(el.querySelectorAll('[data-testid="run-step"]').length).toBe(2);
    expect(el.textContent).toContain('agent: unit not found');
  });

  it('groups steps by server', () => {
    const g = groupSteps([
      { serverId: 'a', serverName: 'a', index: 0 },
      { serverId: 'b', serverName: 'b', index: 0 },
      { serverId: 'a', serverName: 'a', index: 1 },
    ] as never);
    expect(g.map((x) => [x.serverId, x.steps.length])).toEqual([
      ['a', 2],
      ['b', 1],
    ]);
  });
});
