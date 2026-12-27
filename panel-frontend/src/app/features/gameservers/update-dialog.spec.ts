import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { TEXTE } from '../../i18n/texte';
import { DEFAULT_GAMESERVERS_SETTINGS, GAMESERVERS_SETTINGS } from './gameservers-settings';
import { UpdateGameDialog, type UpdateGameChoice, type UpdateGameData } from './update-dialog';

const L = TEXTE.gameserver.update;

function setup(data: UpdateGameData = { name: 'mc1', steam: false }) {
  const close = vi.fn<(result?: UpdateGameChoice) => void>();
  TestBed.configureTestingModule({
    providers: [
      { provide: DialogRef, useValue: { close } },
      { provide: DIALOG_DATA, useValue: data },
      { provide: GAMESERVERS_SETTINGS, useValue: DEFAULT_GAMESERVERS_SETTINGS },
    ],
  });
  const fixture = TestBed.createComponent(UpdateGameDialog);
  fixture.detectChanges();
  const el = fixture.nativeElement as HTMLElement;
  const input = el.querySelector('#update-game-version') as HTMLInputElement;
  const form = el.querySelector('#update-game-form') as HTMLFormElement;
  const cancelBtn = el.querySelector('button[type="button"]') as HTMLButtonElement;
  const submitBtn = el.querySelector('button[type="submit"]') as HTMLButtonElement;
  return { fixture, el, input, form, cancelBtn, submitBtn, close };
}

describe('UpdateGameDialog', () => {
  it('hides SteamCMD validate checkbox for non-Steam games and allows empty version', () => {
    const { el, form, submitBtn, close, fixture } = setup({ name: 'mc1', steam: false });
    expect(el.textContent).toContain(L.titel('mc1'));
    expect(el.querySelector('input[type="checkbox"]')).toBeNull();
    expect(submitBtn.disabled).toBe(false);

    form.dispatchEvent(new Event('submit'));
    expect(close).toHaveBeenCalledWith({ gameVersion: '', validate: false });
    fixture.destroy();
  });

  it('shows SteamCMD validate checkbox and submits trimmed version with validate flag', () => {
    const { el, input, form, close, fixture } = setup({ name: 'valheim', steam: true });
    const checkbox = el.querySelector('input[type="checkbox"]') as HTMLInputElement;
    expect(checkbox).not.toBeNull();
    expect(el.textContent).toContain(L.pruefen);

    input.value = '  1.21.4  ';
    input.dispatchEvent(new Event('input'));
    checkbox.click();
    fixture.detectChanges();

    form.dispatchEvent(new Event('submit'));
    expect(close).toHaveBeenCalledWith({ gameVersion: '1.21.4', validate: true });
    fixture.destroy();
  });

  it('blocks submit and shows error for invalid version until corrected', () => {
    const { el, input, form, submitBtn, close, fixture } = setup({ name: 'mc1', steam: false });
    input.value = '1.21; rm -rf /';
    input.dispatchEvent(new Event('input'));
    fixture.detectChanges();

    expect(submitBtn.disabled).toBe(true);
    expect(el.textContent).toContain(TEXTE.gameserver.anlegen.versionFalsch);
    form.dispatchEvent(new Event('submit'));
    expect(close).not.toHaveBeenCalled();

    input.value = '';
    input.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    expect(submitBtn.disabled).toBe(false);
    expect(el.textContent).not.toContain(TEXTE.gameserver.anlegen.versionFalsch);
    fixture.destroy();
  });

  it('closes with undefined when canceled', () => {
    const { cancelBtn, close, fixture } = setup();
    cancelBtn.click();
    expect(close).toHaveBeenCalledWith();
    fixture.destroy();
  });
});
