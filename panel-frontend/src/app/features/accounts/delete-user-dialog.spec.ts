import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { TEXTE } from '../../i18n/texte';
import { DeleteUserDialog, type DeleteUserChoice } from './delete-user-dialog';

const L = TEXTE.accounts.loeschen;

async function setup(name = 'deploy') {
  const ref = { close: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: { name } },
    ],
  });
  const fixture = TestBed.createComponent(DeleteUserDialog);
  const el = fixture.nativeElement as HTMLElement;
  const settle = async () => {
    await fixture.whenStable();
    fixture.detectChanges();
  };
  await settle();

  const type = async (value: string) => {
    const input = el.querySelector<HTMLInputElement>('#delete-user-name')!;
    input.value = value;
    input.dispatchEvent(new Event('input'));
    input.dispatchEvent(new Event('blur'));
    await settle();
  };
  const submitForm = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit'));
    await settle();
  };
  const confirmBtn = () =>
    [...el.querySelectorAll('button')].find((b) => b.textContent?.trim() === L.bestaetigen)!;
  const cancelBtn = () =>
    [...el.querySelectorAll('button')].find((b) => b.textContent?.trim() === L.abbrechen)!;
  const homeCheckbox = () =>
    [...el.querySelectorAll('z-checkbox')]
      .find((c) => c.textContent?.trim() === L.home)!
      .querySelector<HTMLInputElement>('input')!;

  return { fixture, el, ref, settle, type, submitForm, confirmBtn, cancelBtn, homeCheckbox };
}

describe('DeleteUserDialog', () => {
  it('renders title and hint with the target user name and disables confirm initially', async () => {
    const { el, confirmBtn } = await setup('deploy');
    expect(el.querySelector('h2')?.textContent).toContain(L.titel('deploy'));
    expect(el.textContent).toContain(L.feldHinweis('deploy'));
    expect(confirmBtn().disabled).toBe(true);
    expect(el.textContent).not.toContain(L.homeWarnung);
  });

  it.each(['deplo', 'Deploy', ' deploy', 'deploy '])(
    'rejects non-exact confirmation "%s"',
    async (value) => {
      const { el, ref, type, submitForm, confirmBtn } = await setup('deploy');
      await type(value);
      expect(confirmBtn().disabled).toBe(true);
      await submitForm();
      expect(el.textContent).toContain(L.feldFalsch);
      expect(ref.close).not.toHaveBeenCalled();
    },
  );

  it('closes with removeHome=false when checkbox is not selected', async () => {
    const { ref, type, submitForm, confirmBtn } = await setup('deploy');
    await type('deploy');
    expect(confirmBtn().disabled).toBe(false);
    await submitForm();
    expect(ref.close).toHaveBeenCalledWith({
      confirmName: 'deploy',
      removeHome: false,
    } satisfies DeleteUserChoice);
  });

  it('shows warning when removeHome is toggled on and off', async () => {
    const { el, ref, type, submitForm, homeCheckbox, settle } = await setup('deploy');
    homeCheckbox().click();
    await settle();
    expect(el.textContent).toContain(L.homeWarnung);

    homeCheckbox().click();
    await settle();
    expect(el.textContent).not.toContain(L.homeWarnung);

    homeCheckbox().click();
    await settle();
    await type('deploy');
    await submitForm();
    expect(ref.close).toHaveBeenCalledWith({
      confirmName: 'deploy',
      removeHome: true,
    } satisfies DeleteUserChoice);
  });

  it('closes without value when cancel is clicked', async () => {
    const { ref, cancelBtn } = await setup('deploy');
    cancelBtn().click();
    expect(ref.close).toHaveBeenCalledWith();
  });
});
