import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { By } from '@angular/platform-browser';
import { ZToast } from 'zenit-ui';
import { PhCodeBlock } from '../../placeholders/code-block/code-block';
import { TEXTE } from '../../i18n/texte';
import { CleanupDialog } from './cleanup-dialog';

const T = TEXTE.kubernetes.aufraeumen;
const COMMAND = 'kubectl delete namespace zenitdeck-system';

function setup(command = COMMAND) {
  const ref = { close: vi.fn() };
  const toast = { success: vi.fn(), error: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: DIALOG_DATA, useValue: { command } },
      { provide: DialogRef, useValue: ref },
      { provide: ZToast, useValue: toast },
    ],
  });
  const fixture = TestBed.createComponent(CleanupDialog);
  fixture.detectChanges();
  return { fixture, el: fixture.nativeElement as HTMLElement, ref, toast };
}

describe('CleanupDialog', () => {
  it('renders title, explanation and cleanup command', () => {
    const { el } = setup();
    expect(el.textContent).toContain(T.titel);
    expect(el.textContent).toContain(T.text);
    const textarea = el.querySelector<HTMLTextAreaElement>('textarea')!;
    expect(textarea.value).toBe(COMMAND);
  });

  it('reports copy success and failure via toast', () => {
    const { fixture, toast } = setup();
    const block = fixture.debugElement.query(By.directive(PhCodeBlock))
      .componentInstance as PhCodeBlock;

    block.copied.emit();
    expect(toast.success).toHaveBeenCalledWith(TEXTE.kubernetes.import.kopiert);

    block.copyFailed.emit(new Error('denied'));
    expect(toast.error).toHaveBeenCalledWith(TEXTE.kubernetes.import.kopierenFehler);
  });

  it('closes when the done button is clicked', () => {
    const { el, ref } = setup();
    const button = [...el.querySelectorAll('button')].find(
      (b) => b.textContent?.trim() === T.fertig,
    )!;
    button.click();
    expect(ref.close).toHaveBeenCalledTimes(1);
  });
});
