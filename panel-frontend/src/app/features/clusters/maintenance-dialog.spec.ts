import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { TEXTE } from '../../i18n/texte';
import { CLUSTERS_SETTINGS, DEFAULT_CLUSTERS_SETTINGS } from './clusters-settings';
import { MaintenanceDialog, type MaintenanceDialogData } from './maintenance-dialog';
import { fromLocalInput, toLocalInput } from './maintenance-model';
import { buttonByText, settle, typeInto } from './spec-helpers';

const W = TEXTE.cluster.wartung;
const HOUR = 3_600_000;
const DAY = 24 * HOUR;

async function setup(data: Partial<MaintenanceDialogData> = {}) {
  const ref = { close: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: { serverName: 'web-01', ...data } satisfies MaintenanceDialogData },
      { provide: CLUSTERS_SETTINGS, useValue: DEFAULT_CLUSTERS_SETTINGS },
    ],
  });
  const fixture = TestBed.createComponent(MaintenanceDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const submitForm = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
  };
  return { fixture, el, ref, submitForm };
}

const errors = (el: HTMLElement) =>
  [...el.querySelectorAll('.z-field__error, [role="alert"]')].map((e) => e.textContent?.trim() ?? '');

describe('MaintenanceDialog', () => {
  it('prefills default duration for a new window and displays timezone hint', async () => {
    const before = Date.now();
    const { el } = await setup();
    expect(el.textContent).toContain(W.dialogTitel('web-01'));
    const tz = Intl.DateTimeFormat().resolvedOptions().timeZone;
    expect(el.textContent).toContain(W.endeHinweis(tz));

    const untilInput = el.querySelector<HTMLInputElement>('#maintenance-until')!;
    const parsed = fromLocalInput(untilInput.value)!;
    const expected = before + DEFAULT_CLUSTERS_SETTINGS.maintenance.defaultDurationHours * HOUR;
    expect(Math.abs(parsed.getTime() - expected)).toBeLessThan(120_000);
    expect(untilInput.min).toBeTruthy();
    expect(el.querySelector<HTMLTextAreaElement>('#maintenance-reason')!.value).toBe('');
  });

  it('prefills existing window values and closes with trimmed reason', async () => {
    const existing = new Date(Date.now() + 4 * HOUR);
    existing.setSeconds(0, 0);
    const { el, ref, submitForm } = await setup({ until: existing, reason: 'Old reason' });

    const untilInput = el.querySelector<HTMLInputElement>('#maintenance-until')!;
    const reasonInput = el.querySelector<HTMLTextAreaElement>('#maintenance-reason')!;
    expect(untilInput.value).toBe(toLocalInput(existing));
    expect(reasonInput.value).toBe('Old reason');

    typeInto(reasonInput, '  Kernel update  ');
    await submitForm();

    expect(ref.close).toHaveBeenCalledWith({ until: existing, reason: 'Kernel update' });
  });

  it.each([
    {
      name: 'missing end date',
      until: '',
      reason: 'Kernel',
      expected: W.endeFehlt,
    },
    {
      name: 'past end date',
      until: toLocalInput(new Date(Date.now() - HOUR)),
      reason: 'Kernel',
      expected: W.endeVergangen,
    },
    {
      name: 'end date beyond max duration',
      until: toLocalInput(new Date(Date.now() + (DEFAULT_CLUSTERS_SETTINGS.maintenance.maxDurationDays + 2) * DAY)),
      reason: 'Kernel',
      expected: W.endeZuWeit(DEFAULT_CLUSTERS_SETTINGS.maintenance.maxDurationDays),
    },
    {
      name: 'blank reason',
      until: toLocalInput(new Date(Date.now() + 2 * HOUR)),
      reason: '   ',
      expected: W.grundFehlt,
    },
    {
      name: 'reason too long',
      until: toLocalInput(new Date(Date.now() + 2 * HOUR)),
      reason: 'x'.repeat(DEFAULT_CLUSTERS_SETTINGS.maintenance.reasonMaxLength + 1),
      expected: W.grundZuLang(DEFAULT_CLUSTERS_SETTINGS.maintenance.reasonMaxLength),
    },
  ])('rejects $name without closing', async ({ until, reason, expected }) => {
    const { el, ref, submitForm } = await setup();
    typeInto(el.querySelector<HTMLInputElement>('#maintenance-until')!, until);
    typeInto(el.querySelector<HTMLTextAreaElement>('#maintenance-reason')!, reason);
    await submitForm();
    expect(ref.close).not.toHaveBeenCalled();
    expect(errors(el)).toContain(expected);
  });

  it('closes without value when cancelled', async () => {
    const { el, ref } = await setup();
    buttonByText(el, W.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith();
  });
});
