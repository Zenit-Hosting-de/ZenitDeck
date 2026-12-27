import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { DEFAULT_K8S_EXPLORER_SETTINGS, K8S_EXPLORER_SETTINGS } from './k8s-explorer-settings';
import { ScaleDialog, type ScaleDialogData } from './scale-dialog';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sExplorer;

describe('ScaleDialog', () => {
  afterEach(() => TestBed.resetTestingModule());

  function setup(data: ScaleDialogData, scaleMax = 100) {
    const ref = { close: vi.fn() };
    TestBed.configureTestingModule({
      providers: [
        { provide: DIALOG_DATA, useValue: data },
        { provide: DialogRef, useValue: ref },
        {
          provide: K8S_EXPLORER_SETTINGS,
          useValue: { ...DEFAULT_K8S_EXPLORER_SETTINGS, scaleMax },
        },
      ],
    });
    const fixture = TestBed.createComponent(ScaleDialog);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const input = el.querySelector<HTMLInputElement>('#k8s-scale-replicas')!;
    const submit = buttonByText(el, T.skalieren.bestaetigen);
    const cancel = buttonByText(el, T.abbrechen);
    return { fixture, el, input, submit, cancel, ref };
  }

  it('defaults to current replicas and disables confirm when unchanged', () => {
    const { el, input, submit } = setup({ name: 'api', current: 3 });
    expect(input.value).toBe('3');
    expect(submit.disabled).toBe(true);
    expect(el.textContent).toContain(T.skalieren.titel('api'));
  });

  it('defaults to 1 with unknown hint when current is undefined', () => {
    const { el, input, submit } = setup({ name: 'api', current: undefined }, 50);
    expect(input.value).toBe('1');
    expect(submit.disabled).toBe(false);
    expect(el.textContent).toContain(T.skalieren.hinweis(T.unbekannt, 50));
  });

  it('validates input on blur/submit and closes only with a valid integer', async () => {
    const { fixture, el, input, submit, ref } = setup({ name: 'api', current: 2 }, 10);

    typeInto(input, '11');
    await settle(fixture, 2);
    expect(submit.disabled).toBe(true);
    expect(el.textContent).toContain(T.skalieren.ungueltig(10));

    el.querySelector('form')!.dispatchEvent(new Event('submit'));
    expect(ref.close).not.toHaveBeenCalled();

    typeInto(input, '0');
    await settle(fixture, 2);
    expect(el.querySelector('z-alert')?.textContent).toContain(T.skalieren.null);
    expect(submit.disabled).toBe(false);

    el.querySelector('form')!.dispatchEvent(new Event('submit'));
    expect(ref.close).toHaveBeenCalledWith(0);
  });

  it('closes without a value on cancel', () => {
    const { cancel, ref } = setup({ name: 'api', current: 2 });
    cancel.click();
    expect(ref.close).toHaveBeenCalledWith();
  });
});
