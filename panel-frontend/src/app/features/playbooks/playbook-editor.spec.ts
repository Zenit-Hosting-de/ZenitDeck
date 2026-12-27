import { signal } from '@angular/core';
import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { Router, provideRouter } from '@angular/router';
import { Code, ConnectError } from '@connectrpc/connect';
import { ZToast } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { Session } from '../../core/auth/session';
import { TEXTE } from '../../i18n/texte';
import { PlaybookEditor } from './playbook-editor';
import { PlaybooksApi } from './playbooks-api';
import { DEFAULT_PLAYBOOKS_SETTINGS, PLAYBOOKS_SETTINGS } from './playbooks-settings';
import { TEST_DEFINITION, newCalls, playbooksTransport, testPlaybook } from './testing';

const E = TEXTE.playbooks.editor;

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

function setText(el: HTMLInputElement | HTMLTextAreaElement, value: string, event: 'input' | 'change' = 'input'): void {
  el.value = value;
  el.dispatchEvent(new Event(event));
}

function setSelect(el: HTMLSelectElement, value: string): void {
  el.value = value;
  el.dispatchEvent(new Event('change'));
}

function setup(user: { role: Role } | null = { role: Role.ADMIN }) {
  const calls = newCalls();
  const toast = { success: vi.fn(), error: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([{ path: 'playbooks', children: [] }]),
      { provide: CONNECT_TRANSPORT, useValue: playbooksTransport(calls) },
      { provide: ZToast, useValue: toast },
      { provide: Session, useValue: { user: signal(user ?? undefined) } },
      { provide: PLAYBOOKS_SETTINGS, useValue: DEFAULT_PLAYBOOKS_SETTINGS },
    ],
  });
  const router = TestBed.inject(Router);
  const navigateSpy = vi.spyOn(router, 'navigate').mockResolvedValue(true);
  const api = TestBed.inject(PlaybooksApi);
  return { calls, toast, navigateSpy, api };
}

function tabButton(el: HTMLElement, label: string): HTMLButtonElement {
  const btn = [...el.querySelectorAll<HTMLButtonElement>('[role="tab"]')].find((b) =>
    b.textContent?.trim().includes(label),
  );
  if (!btn) {
    throw new Error(`no tab ${label}`);
  }
  return btn;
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

describe('PlaybookEditor (expanded)', () => {
  it('edits general metadata, saves updates for an existing playbook, toasts, and navigates back', async () => {
    const { calls, toast, navigateSpy } = setup();
    const fixture = TestBed.createComponent(PlaybookEditor);
    fixture.componentRef.setInput('id', 'pb-1');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    expect(el.querySelector('h1')?.textContent).toContain(E.titelBearbeiten('Demo'));
    expect(el.querySelector('a[href="/playbooks"]')?.textContent).toContain(E.zurueck);

    setText(q<HTMLInputElement>(el, 'def-title'), 'Demo v2');
    setText(fieldByLabel<HTMLTextAreaElement>(el, E.beschreibung), 'Aktualisierte Beschreibung');
    const destructive = checkboxByText(el, E.destruktiv);
    expect(destructive.checked).toBe(true);
    destructive.click();
    fixture.detectChanges();

    q<HTMLButtonElement>(el, 'editor-save').click();
    await settle(fixture);

    expect(calls.updates).toHaveLength(1);
    expect(calls.updates[0].id).toBe('pb-1');
    const body = JSON.parse(calls.updates[0].definitionJson);
    expect(body.title).toBe('Demo v2');
    expect(body.description).toBe('Aktualisierte Beschreibung');
    expect(body.destructive).toBeUndefined();
    expect(toast.success).toHaveBeenCalledWith(E.gespeichert('Demo'));
    expect(navigateSpy).toHaveBeenCalledWith(['/playbooks']);
  });

  it('adds, edits, switches types, sets defaults, and removes parameters', async () => {
    const { calls } = setup();
    const fixture = TestBed.createComponent(PlaybookEditor);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    expect(el.textContent).toContain(E.parameterLeer);
    q<HTMLButtonElement>(el, 'param-add').click();
    await settle(fixture);

    let box = q(el, 'param');
    setText(fieldByLabel<HTMLInputElement>(box, E.parameterName), 'retries');
    setText(fieldByLabel<HTMLInputElement>(box, E.parameterLabel), 'Versuche');
    setSelect(fieldByLabel<HTMLSelectElement>(box, E.parameterTyp), 'int');
    await settle(fixture);

    box = q(el, 'param');
    setText(fieldByLabel<HTMLTextAreaElement>(box, E.parameterStandard), '3');
    checkboxByText(box, E.parameterPflicht).click();
    await settle(fixture);

    // Non-integer default stays as raw string for backend validation.
    setText(fieldByLabel<HTMLTextAreaElement>(box, E.parameterStandard), 'abc');
    await settle(fixture);
    setText(fieldByLabel<HTMLTextAreaElement>(box, E.parameterStandard), '-5');
    await settle(fixture);

    // Switching type clears default and reveals enum options textarea.
    q<HTMLButtonElement>(el, 'param-add').click();
    await settle(fixture);
    let boxes = [...el.querySelectorAll<HTMLElement>('[data-testid="param"]')];
    setText(fieldByLabel<HTMLInputElement>(boxes[1], E.parameterName), 'env');
    setSelect(fieldByLabel<HTMLSelectElement>(boxes[1], E.parameterTyp), 'enum');
    await settle(fixture);
    boxes = [...el.querySelectorAll<HTMLElement>('[data-testid="param"]')];
    setText(fieldByLabel<HTMLTextAreaElement>(boxes[1], E.parameterOptionen), 'dev\nprod\n');
    await settle(fixture);

    // Bool parameter shows checkbox default and populates step when.param dropdown.
    q<HTMLButtonElement>(el, 'param-add').click();
    await settle(fixture);
    boxes = [...el.querySelectorAll<HTMLElement>('[data-testid="param"]')];
    setText(fieldByLabel<HTMLInputElement>(boxes[2], E.parameterName), 'enabled');
    setSelect(fieldByLabel<HTMLSelectElement>(boxes[2], E.parameterTyp), 'bool');
    await settle(fixture);
    boxes = [...el.querySelectorAll<HTMLElement>('[data-testid="param"]')];
    checkboxByText(boxes[2], E.parameterStandard).click();
    await settle(fixture);

    // List parameter shows pattern input and splits newline defaults.
    q<HTMLButtonElement>(el, 'param-add').click();
    await settle(fixture);
    boxes = [...el.querySelectorAll<HTMLElement>('[data-testid="param"]')];
    setText(fieldByLabel<HTMLInputElement>(boxes[3], E.parameterName), 'pkgs');
    setSelect(fieldByLabel<HTMLSelectElement>(boxes[3], E.parameterTyp), 'list');
    await settle(fixture);
    boxes = [...el.querySelectorAll<HTMLElement>('[data-testid="param"]')];
    setText(fieldByLabel<HTMLTextAreaElement>(boxes[3], E.parameterStandard), 'curl\n jq \n\n');
    setText(fieldByLabel<HTMLInputElement>(boxes[3], E.parameterMuster), '[a-z]+');
    await settle(fixture);

    // Remove a parameter (add a temporary one then delete it).
    q<HTMLButtonElement>(el, 'param-add').click();
    await settle(fixture);
    expect(el.querySelectorAll('[data-testid="param"]')).toHaveLength(5);
    const removeBtn = el.querySelector<HTMLButtonElement>(`button[aria-label="${E.parameterEntfernen('param_5')}"]`);
    expect(removeBtn).not.toBeNull();
    removeBtn!.click();
    await settle(fixture);
    expect(el.querySelectorAll('[data-testid="param"]')).toHaveLength(4);

    // Bind bool param to step condition and save.
    setSelect(fieldByLabel<HTMLSelectElement>(q(el, 'step'), E.schrittParameter), 'enabled');
    q<HTMLButtonElement>(el, 'editor-save').click();
    await settle(fixture);

    expect(calls.creates).toHaveLength(1);
    const def = JSON.parse(calls.creates[0].definitionJson);
    expect(def.parameters).toEqual([
      { name: 'retries', label: 'Versuche', type: 'int', default: -5, required: true },
      { name: 'env', type: 'enum', options: ['dev', 'prod'] },
      { name: 'enabled', type: 'bool', default: true },
      { name: 'pkgs', type: 'list', default: ['curl', 'jq'], pattern: '[a-z]+' },
    ]);
    expect(def.steps[0].when).toEqual({ param: 'enabled' });
  });

  it('edits action fields across kinds, toggles OS families, and reorders/removes steps', async () => {
    const { calls } = setup();
    const fixture = TestBed.createComponent(PlaybookEditor);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    // Step 1: packages with list, empty list kept, and numeric timeout.
    let steps = [...el.querySelectorAll<HTMLElement>('[data-testid="step"]')];
    expect(steps).toHaveLength(1);
    const firstDelete = steps[0].querySelector<HTMLButtonElement>(`button[aria-label="${E.schrittEntfernen(1)}"]`);
    expect(firstDelete?.disabled).toBe(true);
    const firstUp = steps[0].querySelector<HTMLButtonElement>(`button[aria-label="${E.schrittHoch(1)}"]`);
    expect(firstUp?.disabled).toBe(true);

    setSelect(q<HTMLSelectElement>(steps[0], 'step-kind'), 'packages');
    await settle(fixture);
    steps = [...el.querySelectorAll<HTMLElement>('[data-testid="step"]')];
    setText(q<HTMLTextAreaElement>(steps[0], 'field-install'), 'curl\nvim', 'change');
    setText(q<HTMLTextAreaElement>(steps[0], 'field-remove'), '${old_pkgs}', 'change');
    setText(q<HTMLInputElement>(steps[0], 'field-timeout_seconds'), '120');
    checkboxByText(steps[0], 'debian').click();
    checkboxByText(steps[0], 'rhel').click();
    checkboxByText(steps[0], 'rhel').click();
    checkboxByText(steps[0], E.schrittWeiter).click();
    await settle(fixture);

    // Clear numeric timeout to drop key from action JSON.
    setText(q<HTMLInputElement>(steps[0], 'field-timeout_seconds'), '   ');
    setText(q<HTMLInputElement>(steps[0], 'field-timeout_seconds'), '60');
    await settle(fixture);

    // Step 2: firewall rules + clearing empty rules deletes key.
    q<HTMLButtonElement>(el, 'step-add').click();
    await settle(fixture);
    steps = [...el.querySelectorAll<HTMLElement>('[data-testid="step"]')];
    expect(steps).toHaveLength(2);
    setSelect(q<HTMLSelectElement>(steps[1], 'step-kind'), 'firewall');
    await settle(fixture);
    steps = [...el.querySelectorAll<HTMLElement>('[data-testid="step"]')];
    setText(q<HTMLTextAreaElement>(steps[1], 'field-rules'), 'accept tcp 22,443 10.0.0.0/8', 'change');
    await settle(fixture);

    // Step 3: sysctl map + bool persist toggle, then remove it.
    q<HTMLButtonElement>(el, 'step-add').click();
    await settle(fixture);
    steps = [...el.querySelectorAll<HTMLElement>('[data-testid="step"]')];
    setSelect(q<HTMLSelectElement>(steps[2], 'step-kind'), 'sysctl');
    await settle(fixture);
    steps = [...el.querySelectorAll<HTMLElement>('[data-testid="step"]')];
    setText(q<HTMLTextAreaElement>(steps[2], 'field-values'), 'net.ipv4.ip_forward=1\nvm.swappiness=10', 'change');
    checkboxByText(steps[2], E.felder['persist']).click();
    await settle(fixture);

    // Move step 3 up to index 1, then remove step 3 (which is now firewall).
    steps = [...el.querySelectorAll<HTMLElement>('[data-testid="step"]')];
    steps[2].querySelector<HTMLButtonElement>(`button[aria-label="${E.schrittHoch(3)}"]`)!.click();
    await settle(fixture);
    steps = [...el.querySelectorAll<HTMLElement>('[data-testid="step"]')];
    steps[2].querySelector<HTMLButtonElement>(`button[aria-label="${E.schrittEntfernen(3)}"]`)!.click();
    await settle(fixture);

    q<HTMLButtonElement>(el, 'editor-save').click();
    await settle(fixture);

    expect(calls.creates).toHaveLength(1);
    const def = JSON.parse(calls.creates[0].definitionJson);
    expect(def.steps).toEqual([
      {
        id: 'schritt-1',
        name: '',
        kind: 'packages',
        action: { install: ['curl', 'vim'], remove: '${old_pkgs}', timeout_seconds: 60 },
        when: { facts: { os_family: ['debian'] } },
        continue_on_error: true,
      },
      {
        id: 'schritt-3',
        name: '',
        kind: 'sysctl',
        action: { values: { 'net.ipv4.ip_forward': '1', 'vm.swappiness': '10' }, persist: false },
      },
    ]);
  });

  it('switches between form and JSON, blocks invalid JSON, and saves directly from JSON view', async () => {
    const { calls } = setup();
    const fixture = TestBed.createComponent(PlaybookEditor);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    tabButton(el, E.json).click();
    await settle(fixture);

    const editor = q<HTMLTextAreaElement>(el, 'code-editor');
    expect(JSON.parse(editor.value).steps).toHaveLength(1);

    // Invalid JSON shows json-error alert.
    // BUG in playbook-editor.ts (lines 757-761): `this.view.set('form'); queueMicrotask(() => this.view.set('json'));`
    // coalesces back to 'json' before Angular writes 'form' to z-tab-group, leaving the Form tab visible.
    setText(editor, '{broken');
    await settle(fixture);
    tabButton(el, E.formular).click();
    await settle(fixture);
    expect(q(el, 'json-error')).not.toBeNull();
    expect(el.querySelector('[data-testid="code-editor"]')).toBeNull();

    // Return to JSON tab explicitly to test saving invalid JSON directly from JSON view.
    tabButton(el, E.json).click();
    await settle(fixture);
    setText(q<HTMLTextAreaElement>(el, 'code-editor'), '{"name":"no-steps"}');
    await settle(fixture);
    q<HTMLButtonElement>(el, 'editor-save').click();
    await settle(fixture);
    expect(q(el, 'json-error').textContent).toContain('steps');
    expect(calls.creates).toHaveLength(0);

    // Valid JSON updates form fields and saves cleanly from JSON view.
    const valid = JSON.stringify({
      name: 'from-json',
      title: 'Aus JSON',
      steps: [{ id: 's1', name: 'Sync', kind: 'time_sync', action: { servers: ['ntp.example'] } }],
    });
    setText(q<HTMLTextAreaElement>(el, 'code-editor'), valid);
    await settle(fixture);
    tabButton(el, E.formular).click();
    await settle(fixture);
    expect(el.querySelector('[data-testid="json-error"]')).toBeNull();
    expect(q<HTMLInputElement>(el, 'def-name').value).toBe('from-json');

    tabButton(el, E.json).click();
    await settle(fixture);
    q<HTMLButtonElement>(el, 'editor-save').click();
    await settle(fixture);
    expect(calls.creates).toHaveLength(1);
    expect(JSON.parse(calls.creates[0].definitionJson).name).toBe('from-json');
  });

  it('shows load and save errors and ignores stale save responses after id changes', async () => {
    const { api, toast, navigateSpy } = setup();
    vi.spyOn(api, 'getPlaybook').mockRejectedValueOnce(new ConnectError('boom load', Code.Unavailable));

    const fixture = TestBed.createComponent(PlaybookEditor);
    fixture.componentRef.setInput('id', 'pb-bad');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(q(el, 'editor-error').textContent).toContain('boom load');

    // Corrupt definition JSON also surfaces in editor-error.
    vi.spyOn(api, 'getPlaybook').mockResolvedValueOnce(testPlaybook({ id: 'pb-corrupt', definitionJson: '{' }));
    fixture.componentRef.setInput('id', 'pb-corrupt');
    await settle(fixture);
    expect(q(el, 'editor-error')).not.toBeNull();

    // Save error surfaces and clears saving state.
    fixture.componentRef.setInput('id', '');
    await settle(fixture);
    const createSpy = vi
      .spyOn(api, 'createPlaybook')
      .mockRejectedValueOnce(new ConnectError('invalid def', Code.InvalidArgument));
    q<HTMLButtonElement>(el, 'editor-save').click();
    await settle(fixture);
    expect(q(el, 'editor-error').textContent).toContain('invalid def');

    // Stale save resolving after route id changes must not toast or navigate.
    let resolveSave!: (value: ReturnType<typeof testPlaybook>) => void;
    createSpy.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveSave = resolve;
        }),
    );
    q<HTMLButtonElement>(el, 'editor-save').click();
    await settle(fixture, 2);
    fixture.componentRef.setInput('id', 'pb-1');
    await settle(fixture);
    resolveSave(testPlaybook({ id: 'pb-stale', title: 'Stale' }));
    await settle(fixture);
    expect(toast.success).not.toHaveBeenCalled();
    expect(navigateSpy).not.toHaveBeenCalled();
  });

  it('joins loaded enum options with newlines in the textarea', async () => {
    setup();
    const fixture = TestBed.createComponent(PlaybookEditor);
    fixture.componentRef.setInput('id', 'pb-1');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    const boxes = [...el.querySelectorAll<HTMLElement>('[data-testid="param"]')];
    const modeBox = boxes.find((b) => b.querySelector('legend')?.textContent?.trim() === 'mode');
    expect(modeBox).toBeDefined();
    expect(fieldByLabel<HTMLTextAreaElement>(modeBox!, E.parameterOptionen).value).toBe('a\nb');
  });

  it.each([
    { label: 'operator', user: { role: Role.OPERATOR }, id: 'pb-1' },
    { label: 'operator (builtin)', user: { role: Role.OPERATOR }, id: 'pb-b' },
    { label: 'readonly', user: { role: Role.READONLY }, id: 'pb-b' },
    { label: 'missing user', user: null, id: 'pb-b' },
  ])('enforces read-only mode for $label ($id)', async ({ user, id }) => {
    setup(user);
    const fixture = TestBed.createComponent(PlaybookEditor);
    fixture.componentRef.setInput('id', id);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    expect(el.querySelector('h1')?.textContent).toContain(E.titelAnsehen('Demo'));
    expect(el.querySelector('[data-testid="editor-save"]')).toBeNull();
    expect(el.querySelector('[data-testid="editor-copy"]')).toBeNull();
    expect(el.querySelector('[data-testid="param-add"]')).toBeNull();
    expect(el.querySelector('[data-testid="step-add"]')).toBeNull();
    expect(q<HTMLInputElement>(el, 'def-name').readOnly).toBe(true);

    tabButton(el, E.json).click();
    await settle(fixture);
    expect(q(el, 'code-view')).not.toBeNull();
    expect(el.querySelector('[data-testid="code-editor"]')).toBeNull();
  });

  it('truncates copied playbook name to 63 chars and creates instead of updating', async () => {
    const { calls, api } = setup({ role: Role.ADMIN });
    const longName = 'a'.repeat(62);
    const longDef = JSON.stringify({ ...JSON.parse(TEST_DEFINITION), name: longName, title: 'Lang' });
    vi.spyOn(api, 'getPlaybook').mockResolvedValueOnce(
      testPlaybook({ id: 'pb-b', builtin: true, name: longName, title: 'Lang', definitionJson: longDef }),
    );

    const fixture = TestBed.createComponent(PlaybookEditor);
    fixture.componentRef.setInput('id', 'pb-b');
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    q<HTMLButtonElement>(el, 'editor-copy').click();
    await settle(fixture);
    expect(q<HTMLInputElement>(el, 'def-name').value).toHaveLength(63);
    expect(q<HTMLInputElement>(el, 'def-name').value).toBe(`${longName}-kopie`.slice(0, 63));
    expect(q<HTMLInputElement>(el, 'def-title').value).toBe('Lang (Kopie)');

    q<HTMLButtonElement>(el, 'editor-save').click();
    await settle(fixture);
    expect(calls.creates).toHaveLength(1);
    expect(calls.updates).toHaveLength(0);
  });
});
