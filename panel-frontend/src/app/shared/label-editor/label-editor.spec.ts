import { ChangeDetectionStrategy, Component, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { form, submit } from '@angular/forms/signals';
import { DEFAULT_APP_SETTINGS } from '../../core/settings/app-settings';
import { TEXTE } from '../../i18n/texte';
import { LabelEditor } from './label-editor';
import { labelRowsSchema } from './label-schema';
import type { LabelRow } from './labels';

@Component({
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [LabelEditor],
  template: `<app-label-editor [rows]="rowsForm" />`,
})
class TestHost {
  readonly rows = signal<LabelRow[]>([]);
  readonly rowsForm = form(this.rows, labelRowsSchema(DEFAULT_APP_SETTINGS));

  async submitInvalid(): Promise<void> {
    await submit(this.rowsForm, async () => undefined);
  }
}

@Component({
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [LabelEditor],
  template: `
    <app-label-editor [rows]="firstForm" />
    <app-label-editor [rows]="secondForm" />
  `,
})
class DualHost {
  readonly firstForm = form(signal<LabelRow[]>([{ key: 'a', value: '1' }]), labelRowsSchema(DEFAULT_APP_SETTINGS));
  readonly secondForm = form(signal<LabelRow[]>([{ key: 'b', value: '2' }]), labelRowsSchema(DEFAULT_APP_SETTINGS));
}

async function setup(initial: LabelRow[] = []) {
  const fixture = TestBed.createComponent(TestHost);
  fixture.componentInstance.rows.set(initial);
  const el = fixture.nativeElement as HTMLElement;
  document.body.append(el);
  await fixture.whenStable();

  const inputs = () => [...el.querySelectorAll<HTMLInputElement>('input')];
  const removeButtons = () => [...el.querySelectorAll<HTMLButtonElement>('.label-editor__remove')];
  const addButton = () =>
    [...el.querySelectorAll<HTMLButtonElement>('button')].find((b) =>
      b.textContent?.includes(TEXTE.labels.hinzufuegen),
    )!;
  const settle = async () => {
    await fixture.whenStable();
    await new Promise<void>((resolve) => queueMicrotask(resolve));
    await fixture.whenStable();
  };

  return { fixture, el, inputs, removeButtons, addButton, settle };
}

describe('LabelEditor', () => {
  afterEach(() => {
    document.body.innerHTML = '';
    TestBed.resetTestingModule();
  });

  it('shows the empty state when there are no labels and hides decorative button icon', async () => {
    const { el, addButton } = await setup();
    expect(el.textContent).toContain(TEXTE.labels.keine);
    expect(addButton().querySelector('z-icon')?.getAttribute('aria-hidden')).toBe('true');
  });

  it('adds a row, moves focus to its key input, and sets input correction attributes', async () => {
    const { inputs, addButton, settle } = await setup();
    addButton().click();
    await settle();

    const [keyInput, valueInput] = inputs();
    expect(document.activeElement).toBe(keyInput);
    expect(keyInput.getAttribute('autocomplete')).toBe('off');
    expect(keyInput.getAttribute('autocapitalize')).toBe('none');
    expect(keyInput.getAttribute('autocorrect')).toBe('off');
    expect(keyInput.getAttribute('spellcheck')).toBe('false');
    expect(valueInput.getAttribute('autocomplete')).toBe('off');
    expect(valueInput.getAttribute('autocorrect')).toBe('off');
    expect(valueInput.getAttribute('spellcheck')).toBe('false');
  });

  it('uses explicit labels on the first row and aria-label on subsequent rows', async () => {
    const { el, inputs } = await setup([
      { key: 'env', value: 'prod' },
      { key: 'team', value: 'ops' },
    ]);

    const [key0, value0, key1, value1] = inputs();
    expect(el.querySelector(`label[for="${key0.id}"]`)?.textContent).toContain(TEXTE.labels.schluessel);
    expect(key0.hasAttribute('aria-label')).toBe(false);
    expect(el.querySelector(`label[for="${value0.id}"]`)?.textContent).toContain(TEXTE.labels.wert);
    expect(value0.hasAttribute('aria-label')).toBe(false);

    expect(el.querySelector(`label[for="${key1.id}"]`)).toBeNull();
    expect(key1.getAttribute('aria-label')).toBe(TEXTE.labels.schluessel);
    expect(el.querySelector(`label[for="${value1.id}"]`)).toBeNull();
    expect(value1.getAttribute('aria-label')).toBe(TEXTE.labels.wert);
  });

  it('names icon-only remove buttons with trimmed keys and hides decorative icons', async () => {
    const { removeButtons } = await setup([
      { key: 'env', value: 'prod' },
      { key: '   ', value: '' },
    ]);

    const [btn0, btn1] = removeButtons();
    expect(btn0.getAttribute('aria-label')).toBe(TEXTE.labels.entfernen('env'));
    expect(btn0.querySelector('z-icon')?.getAttribute('aria-hidden')).toBe('true');
    expect(btn1.getAttribute('aria-label')).toBe(TEXTE.labels.entfernen(''));
  });

  it('keeps focus inside the editor when removing rows', async () => {
    const { removeButtons, addButton, settle } = await setup([
      { key: 'a', value: '1' },
      { key: 'b', value: '2' },
    ]);

    removeButtons()[0].click();
    await settle();
    expect(removeButtons()).toHaveLength(1);
    expect(document.activeElement).toBe(removeButtons()[0]);

    removeButtons()[0].click();
    await settle();
    expect(removeButtons()).toHaveLength(0);
    expect(document.activeElement).toBe(addButton());
  });

  it('focuses the previous row remove button when removing the last remaining row of multiple', async () => {
    const { removeButtons, settle } = await setup([
      { key: 'a', value: '1' },
      { key: 'b', value: '2' },
    ]);

    removeButtons()[1].click();
    await settle();
    expect(removeButtons()).toHaveLength(1);
    expect(document.activeElement).toBe(removeButtons()[0]);
    expect(removeButtons()[0].getAttribute('aria-label')).toBe(TEXTE.labels.entfernen('a'));
  });

  it('wires field errors via aria-invalid/aria-describedby and announces duplicates with role="alert"', async () => {
    const { fixture, el, inputs, settle } = await setup([
      { key: 'env', value: '1' },
      { key: 'env', value: '2' },
      { key: '', value: '3' },
    ]);

    expect(inputs()[4].hasAttribute('aria-invalid')).toBe(false);
    expect(el.querySelector('[role="alert"]')).toBeNull();

    await fixture.componentInstance.submitInvalid();
    await settle();

    const emptyKey = inputs()[4];
    expect(emptyKey.getAttribute('aria-invalid')).toBe('true');
    const errorId = emptyKey.getAttribute('aria-describedby');
    expect(errorId).toBeTruthy();
    expect(el.querySelector(`#${errorId}`)?.textContent).toContain(TEXTE.labels.schluesselFehlt);

    const alert = el.querySelector('[role="alert"]');
    expect(alert?.textContent).toContain(TEXTE.labels.doppelt('env'));
  });

  it('generates distinct element IDs when multiple editors are rendered', async () => {
    const fixture = TestBed.createComponent(DualHost);
    await fixture.whenStable();
    const el = fixture.nativeElement as HTMLElement;
    const ids = [...el.querySelectorAll('input')].map((input) => input.id);
    expect(ids).toHaveLength(4);
    expect(new Set(ids).size).toBe(4);
  });
});
