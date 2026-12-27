import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { TEXTE } from '../../i18n/texte';
import { buttonByText, settle, typeInto } from '../clusters/spec-helpers';
import { DeleteStackDialog } from './delete-stack-dialog';

const L = TEXTE.compose.loeschen;

async function setup(name = 'web-prod') {
  const closed: (string | undefined)[] = [];
  TestBed.configureTestingModule({
    providers: [
      { provide: DIALOG_DATA, useValue: { name } },
      { provide: DialogRef, useValue: { close: (v?: string) => closed.push(v) } },
    ],
  });
  const fixture = TestBed.createComponent(DeleteStackDialog);
  await settle(fixture, 2);
  const el = fixture.nativeElement as HTMLElement;
  const input = () => el.querySelector<HTMLInputElement>('#delete-stack-name')!;
  const confirmBtn = () => buttonByText(el, L.bestaetigen);
  const cancelBtn = () => buttonByText(el, L.abbrechen);
  return { fixture, el, closed, input, confirmBtn, cancelBtn };
}

describe('DeleteStackDialog', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('renders stack name in title and hint and keeps confirm disabled initially', async () => {
    const { el, confirmBtn } = await setup('my-stack');
    expect(el.textContent).toContain(L.titel('my-stack'));
    expect(el.textContent).toContain(L.feldHinweis('my-stack'));
    expect(el.textContent).not.toContain(L.feldFalsch);
    expect(confirmBtn().disabled).toBe(true);
  });

  it('rejects mismatched names, case differences, and extra whitespace', async () => {
    const { fixture, el, closed, input, confirmBtn } = await setup('web-prod');

    for (const candidate of ['web-pro', 'Web-Prod', 'web-prod ']) {
      typeInto(input(), candidate);
      await settle(fixture, 2);
      expect(confirmBtn().disabled).toBe(true);
      expect(el.textContent).toContain(L.feldFalsch);
    }

    el.querySelector('form')!.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await settle(fixture, 2);
    expect(closed).toEqual([]);
  });

  it('closes with the exact stack name on submit', async () => {
    const { fixture, el, closed, input, confirmBtn } = await setup('web-prod');

    typeInto(input(), 'web-prod');
    await settle(fixture, 2);
    expect(confirmBtn().disabled).toBe(false);
    expect(el.textContent).not.toContain(L.feldFalsch);

    el.querySelector('form')!.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    await settle(fixture, 2);
    expect(closed).toEqual(['web-prod']);
  });

  it('closes with undefined when canceled', async () => {
    const { cancelBtn, closed } = await setup('web-prod');
    cancelBtn().click();
    expect(closed).toEqual([undefined]);
  });
});
