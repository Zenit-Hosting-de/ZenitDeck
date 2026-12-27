import { ChangeDetectionStrategy, Component, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { TEXTE } from '../../i18n/texte';
import { buttonByText } from '../clusters/spec-helpers';
import { newEnvRow, storedEnvRows, validateEnv, type EnvRow, type EnvValidation } from './compose-model';
import { EnvEditor } from './env-editor';

const E = TEXTE.compose.editor;

@Component({
  selector: 'app-env-editor-host',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [EnvEditor],
  template: `
    <app-compose-env-editor
      [(rows)]="rows"
      [validation]="validation()"
      [readonly]="readonly()"
    />
  `,
})
class HostComponent {
  readonly rows = signal<EnvRow[]>([]);
  readonly validation = signal<EnvValidation | undefined>(undefined);
  readonly readonly = signal(false);
}

function setup(options: {
  rows?: EnvRow[];
  validation?: EnvValidation;
  readonly?: boolean;
} = {}) {
  TestBed.configureTestingModule({ imports: [HostComponent] });
  const fixture = TestBed.createComponent(HostComponent);
  if (options.rows) {
    fixture.componentInstance.rows.set(options.rows);
  }
  if (options.validation) {
    fixture.componentInstance.validation.set(options.validation);
  }
  if (options.readonly !== undefined) {
    fixture.componentInstance.readonly.set(options.readonly);
  }
  fixture.detectChanges();
  return {
    fixture,
    host: fixture.componentInstance,
    el: fixture.nativeElement as HTMLElement,
  };
}

describe('EnvEditor', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('hides the table when empty and appends a secret row when clicking add', () => {
    const { fixture, host, el } = setup();
    expect(el.querySelector('table')).toBeNull();

    buttonByText(el, E.variableHinzufuegen).click();
    fixture.detectChanges();

    expect(host.rows()).toHaveLength(1);
    expect(host.rows()[0]).toMatchObject({
      key: '',
      value: '',
      secret: true,
      stored: false,
      removed: false,
    });
    expect(el.querySelector('table')).not.toBeNull();
  });

  it('edits key and value of a new row and toggles secret masking', () => {
    const row = newEnvRow('API_KEY', 'secret-val', true);
    const { fixture, host, el } = setup({ rows: [row] });

    const keyInput = el.querySelector<HTMLInputElement>(`input[aria-label="${E.variable} 1"]`)!;
    const valueInput = el.querySelector<HTMLInputElement>(`input[aria-label="${E.wert} API_KEY"]`)!;
    const secretCheckbox = el.querySelector<HTMLInputElement>(
      `input[type="checkbox"][aria-label="${E.geheimFuer('API_KEY')}"]`,
    )!;

    expect(keyInput.readOnly).toBe(false);
    expect(valueInput.type).toBe('password');
    expect(secretCheckbox.checked).toBe(true);

    secretCheckbox.click();
    fixture.detectChanges();
    expect(host.rows()[0].secret).toBe(false);
    expect(valueInput.type).toBe('text');

    keyInput.value = 'TOKEN';
    keyInput.dispatchEvent(new Event('input'));
    valueInput.value = 'plain-value';
    valueInput.dispatchEvent(new Event('input'));
    fixture.detectChanges();

    expect(host.rows()[0]).toMatchObject({ key: 'TOKEN', value: 'plain-value', secret: false });
  });

  it('removes a new row completely', () => {
    const row = newEnvRow('TEMP', '1');
    const { fixture, host, el } = setup({ rows: [row] });

    el.querySelector<HTMLButtonElement>(`button[aria-label="${E.variableEntfernen('TEMP')}"]`)!.click();
    fixture.detectChanges();

    expect(host.rows()).toEqual([]);
    expect(el.querySelector('table')).toBeNull();
  });

  it('protects stored key names, shows placeholder, marks for removal and supports undo', () => {
    const [stored] = storedEnvRows(['DB_PASS']);
    const { fixture, host, el } = setup({ rows: [stored] });

    const keyInput = el.querySelector<HTMLInputElement>(`input[aria-label="${E.variable} 1"]`)!;
    const valueInput = el.querySelector<HTMLInputElement>(`input[aria-label="${E.wert} DB_PASS"]`)!;
    expect(keyInput.readOnly).toBe(true);
    expect(valueInput.placeholder).toBe(E.gespeichert);
    expect(valueInput.type).toBe('password');

    valueInput.value = 'rotated';
    valueInput.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    expect(host.rows()[0].value).toBe('rotated');

    el.querySelector<HTMLButtonElement>(`button[aria-label="${E.variableEntfernen('DB_PASS')}"]`)!.click();
    fixture.detectChanges();

    expect(host.rows()[0]).toMatchObject({ key: 'DB_PASS', stored: true, removed: true, value: '' });
    expect(el.textContent).toContain(E.wirdEntfernt);
    const checkbox = el.querySelector<HTMLInputElement>(
      `input[type="checkbox"][aria-label="${E.geheimFuer('DB_PASS')}"]`,
    )!;
    expect(checkbox.disabled).toBe(true);

    el.querySelector<HTMLButtonElement>(
      `button[aria-label="${E.variableWiederherstellen('DB_PASS')}"]`,
    )!.click();
    fixture.detectChanges();

    expect(host.rows()[0]).toMatchObject({ key: 'DB_PASS', stored: true, removed: false, value: '' });
    expect(el.textContent).not.toContain(E.wirdEntfernt);
  });

  it('displays row validation errors with aria linkage and list errors', () => {
    const bad = newEnvRow('1BAD', 'v');
    const second = newEnvRow('OK', 'v');
    const validation = validateEnv([bad, second], {
      keyPattern: /^[A-Za-z_][A-Za-z0-9_]*$/,
      maxVars: 1,
      maxValueBytes: 100,
    });
    const { el } = setup({ rows: [bad, second], validation });

    const keyInput = el.querySelector<HTMLInputElement>(`input[aria-label="${E.variable} 1"]`)!;
    expect(keyInput.getAttribute('aria-invalid')).toBe('true');
    expect(keyInput.getAttribute('aria-describedby')).toBe(`env-err-${bad.uid}`);
    expect(el.querySelector(`#env-err-${bad.uid}`)?.textContent).toContain(E.keyUngueltig);
    expect(el.textContent).toContain(E.zuVieleVariablen(1));

    const okInput = el.querySelector<HTMLInputElement>(`input[aria-label="${E.variable} 2"]`)!;
    expect(okInput.getAttribute('aria-invalid')).toBeNull();
    expect(okInput.getAttribute('aria-describedby')).toBeNull();
  });

  it('hides mutating controls and disables inputs in readonly mode', () => {
    const [stored] = storedEnvRows(['REMOVED_KEY']);
    const { el } = setup({
      rows: [newEnvRow('EDITABLE', 'val'), { ...stored, removed: true }],
      readonly: true,
    });

    const inputs = [...el.querySelectorAll<HTMLInputElement>('input:not([type="checkbox"])')];
    expect(inputs.every((i) => i.readOnly)).toBe(true);
    const checkboxes = [...el.querySelectorAll<HTMLInputElement>('input[type="checkbox"]')];
    expect(checkboxes.every((c) => c.disabled)).toBe(true);
    expect(el.querySelectorAll('button')).toHaveLength(0);
  });
});
