import { DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { TEXTE } from '../../i18n/texte';
import { PruneImagesDialog } from './prune-images-dialog';

function setup() {
  const ref = { close: vi.fn() };
  TestBed.configureTestingModule({
    providers: [{ provide: DialogRef, useValue: ref }],
  });
  const fixture = TestBed.createComponent(PruneImagesDialog);
  fixture.detectChanges();
  return { fixture, el: fixture.nativeElement as HTMLElement, ref };
}

describe('PruneImagesDialog', () => {
  const T = TEXTE.container.images;

  it('renders title, description, and segment options', () => {
    const { el } = setup();
    expect(el.textContent).toContain(T.aufraeumenTitel);
    expect(el.textContent).toContain(T.aufraeumenText);
    const segmentLabels = [...el.querySelectorAll('z-segment button')].map((b) =>
      b.textContent?.trim(),
    );
    expect(segmentLabels).toEqual([T.aufraeumenDangling, T.aufraeumenAlle]);
  });

  it('defaults to dangling only and closes with { all: false }', () => {
    const { el, ref } = setup();
    const confirmBtn = [...el.querySelectorAll('button')].find(
      (b) => b.textContent?.trim() === T.aufraeumen,
    ) as HTMLButtonElement;
    confirmBtn.click();
    expect(ref.close).toHaveBeenCalledWith({ all: false });
  });

  it('closes with { all: true } when all unused is selected', () => {
    const { fixture, el, ref } = setup();
    const allOption = [...el.querySelectorAll('z-segment button')].find(
      (b) => b.textContent?.trim() === T.aufraeumenAlle,
    ) as HTMLButtonElement;
    allOption.click();
    fixture.detectChanges();

    const confirmBtn = [...el.querySelectorAll('button')].find(
      (b) => b.textContent?.trim() === T.aufraeumen,
    ) as HTMLButtonElement;
    confirmBtn.click();
    expect(ref.close).toHaveBeenCalledWith({ all: true });
  });

  it('closes without a choice when canceled', () => {
    const { el, ref } = setup();
    const cancelBtn = [...el.querySelectorAll('button')].find(
      (b) => b.textContent?.trim() === T.abbrechen,
    ) as HTMLButtonElement;
    cancelBtn.click();
    expect(ref.close).toHaveBeenCalledWith();
  });
});
