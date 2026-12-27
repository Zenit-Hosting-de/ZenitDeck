import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { TEXTE } from '../../i18n/texte';
import {
  DeleteGameserverDialog,
  type DeleteGameserverChoice,
  type DeleteGameserverData,
} from './delete-dialog';

const L = TEXTE.gameserver.loeschen;

function setup(name = 'mc1') {
  const close = vi.fn<(result?: DeleteGameserverChoice) => void>();
  TestBed.configureTestingModule({
    providers: [
      { provide: DialogRef, useValue: { close } },
      { provide: DIALOG_DATA, useValue: { name } satisfies DeleteGameserverData },
    ],
  });
  const fixture = TestBed.createComponent(DeleteGameserverDialog);
  fixture.detectChanges();
  const el = fixture.nativeElement as HTMLElement;
  const input = el.querySelector('#delete-gameserver-name') as HTMLInputElement;
  const checkbox = el.querySelector('input[type="checkbox"]') as HTMLInputElement;
  const form = el.querySelector('#delete-gameserver-form') as HTMLFormElement;
  const cancelBtn = el.querySelector('button[type="button"]') as HTMLButtonElement;
  const submitBtn = el.querySelector('button[type="submit"]') as HTMLButtonElement;
  return { fixture, el, input, checkbox, form, cancelBtn, submitBtn, close };
}

function typeName(
  input: HTMLInputElement,
  value: string,
  fixture: { detectChanges: () => void },
) {
  input.value = value;
  input.dispatchEvent(new Event('input'));
  fixture.detectChanges();
}

describe('DeleteGameserverDialog', () => {
  it('renders warning text with disabled submit button and hidden data warning initially', () => {
    const { el, submitBtn, fixture } = setup('survival-01');
    expect(el.textContent).toContain(L.titel('survival-01'));
    expect(el.textContent).toContain(L.text);
    expect(el.textContent).not.toContain(L.datenWarnung);
    expect(submitBtn.disabled).toBe(true);
    fixture.destroy();
  });

  it('shows data warning only when removeData is checked', () => {
    const { el, checkbox, fixture } = setup();
    checkbox.click();
    fixture.detectChanges();
    expect(el.textContent).toContain(L.datenWarnung);

    checkbox.click();
    fixture.detectChanges();
    expect(el.textContent).not.toContain(L.datenWarnung);
    fixture.destroy();
  });

  it('keeps submit disabled and shows validation error for mismatched names', () => {
    const { el, input, form, submitBtn, close, fixture } = setup('mc1');
    for (const wrong of ['', 'mc', 'MC1', 'mc1 ', ' mc1']) {
      typeName(input, wrong, fixture);
      expect(submitBtn.disabled).toBe(true);
    }

    typeName(input, 'MC1', fixture);
    form.dispatchEvent(new Event('submit'));
    fixture.detectChanges();
    expect(close).not.toHaveBeenCalled();
    expect(el.textContent).toContain(L.feldFalsch);
    fixture.destroy();
  });

  it('closes with exact confirmName and removeData choice when valid', () => {
    const first = setup('mc1');
    typeName(first.input, 'mc1', first.fixture);
    expect(first.submitBtn.disabled).toBe(false);
    first.form.dispatchEvent(new Event('submit'));
    expect(first.close).toHaveBeenCalledWith({ confirmName: 'mc1', removeData: false });
    first.fixture.destroy();

    TestBed.resetTestingModule();
    const second = setup('mc2');
    second.checkbox.click();
    typeName(second.input, 'mc2', second.fixture);
    second.form.dispatchEvent(new Event('submit'));
    expect(second.close).toHaveBeenCalledWith({ confirmName: 'mc2', removeData: true });
    second.fixture.destroy();
  });

  it('closes with undefined when canceled', () => {
    const { cancelBtn, close, fixture } = setup();
    cancelBtn.click();
    expect(close).toHaveBeenCalledWith();
    fixture.destroy();
  });
});
