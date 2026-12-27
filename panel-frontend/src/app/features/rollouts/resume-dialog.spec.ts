import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { ResumeDialog, type ResumeDialogData } from './resume-dialog';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.rollouts.fortsetzenDialog;

async function setup(data: ResumeDialogData) {
  const ref = { close: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: data },
    ],
  });
  const fixture = TestBed.createComponent(ResumeDialog);
  await fixture.whenStable();
  fixture.detectChanges();
  const el = fixture.nativeElement as HTMLElement;
  const button = (text: string) =>
    [...el.querySelectorAll('button')].find((b) => b.textContent?.trim() === text)!;
  return { fixture, el, ref, button };
}

describe('ResumeDialog', () => {
  it('preselects retrying failed steps when there are failures and confirms choice', async () => {
    const { fixture, el, ref, button } = await setup({ name: 'Patchday', failedSteps: 3 });
    expect(el.textContent).toContain(T.titel('Patchday'));
    expect(el.textContent).toContain(T.wiederholen);
    expect(el.textContent).toContain(T.wiederholenHinweis(3));

    const checkbox = el.querySelector<HTMLInputElement>('z-checkbox input[type="checkbox"]')!;
    expect(checkbox.checked).toBe(true);

    button(T.bestaetigen).click();
    expect(ref.close).toHaveBeenCalledWith({ retryFailed: true });

    ref.close.mockClear();
    checkbox.click();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(checkbox.checked).toBe(false);

    button(T.bestaetigen).click();
    expect(ref.close).toHaveBeenCalledWith({ retryFailed: false });
  });

  it('uses singular wording for a single failed step and closes empty on cancel', async () => {
    const { el, ref, button } = await setup({ name: 'web', failedSteps: 1 });
    expect(el.textContent).toContain(T.wiederholenHinweis(1));

    button(T.abbrechen).click();
    expect(ref.close).toHaveBeenCalledTimes(1);
    expect(ref.close).toHaveBeenCalledWith();
  });

  it('hides the retry option when no steps failed and confirms with retryFailed false', async () => {
    const { el, ref, button } = await setup({ name: 'web', failedSteps: 0 });
    expect(el.textContent).toContain(T.titel('web'));
    expect(el.querySelector('z-checkbox')).toBeNull();
    expect(el.textContent).not.toContain(T.wiederholen);

    button(T.bestaetigen).click();
    expect(ref.close).toHaveBeenCalledWith({ retryFailed: false });
  });
});
