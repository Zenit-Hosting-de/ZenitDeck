import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { TEXTE } from '../../i18n/texte';
import { RemoveContainerDialog, type RemoveContainerData } from './remove-container-dialog';

function setup(data: RemoveContainerData = { name: 'web', running: false }) {
  const ref = { close: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: data },
    ],
  });
  const fixture = TestBed.createComponent(RemoveContainerDialog);
  fixture.detectChanges();
  return { fixture, el: fixture.nativeElement as HTMLElement, ref };
}

async function settle(fixture: ReturnType<typeof setup>['fixture']): Promise<void> {
  for (let i = 0; i < 3; i++) {
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

describe('RemoveContainerDialog', () => {
  const L = TEXTE.container.entfernen;

  it('starts unchecked for stopped containers and disables confirmation until name matches', () => {
    const { el } = setup({ name: 'db', running: false });
    expect(el.textContent).toContain(L.titel('db'));
    const checkboxes = [...el.querySelectorAll('z-checkbox input[type="checkbox"]')] as HTMLInputElement[];
    expect(checkboxes).toHaveLength(2);
    expect(checkboxes[0].checked).toBe(false);
    expect(checkboxes[1].checked).toBe(false);
    expect(el.textContent).not.toContain(L.volumesWarnung);

    const submitBtn = el.querySelector('button[type="submit"]') as HTMLButtonElement;
    expect(submitBtn.disabled).toBe(true);
  });

  it('preselects force for running containers', () => {
    const { el } = setup({ name: 'web', running: true });
    const checkboxes = [...el.querySelectorAll('z-checkbox input[type="checkbox"]')] as HTMLInputElement[];
    expect(checkboxes[0].checked).toBe(true);
    expect(checkboxes[1].checked).toBe(false);
  });

  it('shows warning alert when removeVolumes is toggled on', () => {
    const { fixture, el } = setup({ name: 'web', running: false });
    const checkboxes = [...el.querySelectorAll('z-checkbox input[type="checkbox"]')] as HTMLInputElement[];
    checkboxes[1].click();
    fixture.detectChanges();
    expect(el.textContent).toContain(L.volumesWarnung);

    checkboxes[1].click();
    fixture.detectChanges();
    expect(el.textContent).not.toContain(L.volumesWarnung);
  });

  it('shows validation error and refuses to close when confirmation name does not match', async () => {
    const { fixture, el, ref } = setup({ name: 'web', running: false });
    const input = el.querySelector('#remove-container-name') as HTMLInputElement;
    input.value = 'wrong';
    input.dispatchEvent(new Event('input'));
    input.dispatchEvent(new Event('blur'));
    fixture.detectChanges();

    const form = el.querySelector('form') as HTMLFormElement;
    form.dispatchEvent(new Event('submit'));
    await settle(fixture);

    expect(el.textContent).toContain(L.feldFalsch);
    expect(ref.close).not.toHaveBeenCalled();
  });

  it('closes with exact confirmation choice when name matches and options are set', async () => {
    const { fixture, el, ref } = setup({ name: 'web', running: true });
    const checkboxes = [...el.querySelectorAll('z-checkbox input[type="checkbox"]')] as HTMLInputElement[];
    checkboxes[1].click();

    const input = el.querySelector('#remove-container-name') as HTMLInputElement;
    input.value = 'web';
    input.dispatchEvent(new Event('input'));
    fixture.detectChanges();

    const submitBtn = el.querySelector('button[type="submit"]') as HTMLButtonElement;
    expect(submitBtn.disabled).toBe(false);

    const form = el.querySelector('form') as HTMLFormElement;
    form.dispatchEvent(new Event('submit'));
    await settle(fixture);

    expect(ref.close).toHaveBeenCalledWith({
      confirmName: 'web',
      force: true,
      removeVolumes: true,
    });
  });

  it('closes without a value when canceled', () => {
    const { el, ref } = setup({ name: 'web', running: false });
    const cancelBtn = [...el.querySelectorAll('button')].find(
      (b) => b.textContent?.trim() === L.abbrechen,
    ) as HTMLButtonElement;
    cancelBtn.click();
    expect(ref.close).toHaveBeenCalledWith();
  });
});
