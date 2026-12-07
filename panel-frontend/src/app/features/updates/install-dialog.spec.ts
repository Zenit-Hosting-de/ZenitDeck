import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { InstallMode, RebootPolicy } from '../../../gen/zenitdeck/api/v1/updates_pb';
import {
  InstallDialog,
  toInstallChoice,
  type InstallChoice,
  type InstallDialogData,
} from './install-dialog';
import { toLocalInputValue } from './update-rows';
import { DEFAULT_UPDATES_SETTINGS, UPDATES_SETTINGS } from './updates-settings';
import { TEXTE } from '../../i18n/texte';

const D = TEXTE.updates.installDialog;

describe('toInstallChoice', () => {
  const base = {
    mode: 'all' as const,
    autoremove: false,
    reboot: 'never' as const,
    when: 'now' as const,
    scheduleAt: '2026-12-24T18:05',
  };
  it.each([
    {
      name: 'all now',
      model: base,
      want: {
        mode: InstallMode.ALL,
        names: [],
        autoremove: false,
        rebootPolicy: RebootPolicy.NEVER,
        scheduleAt: undefined,
      },
    },
    {
      name: 'security with reboot',
      model: {
        ...base,
        mode: 'security' as const,
        reboot: 'if_required' as const,
        autoremove: true,
      },
      want: {
        mode: InstallMode.SECURITY,
        names: [],
        autoremove: true,
        rebootPolicy: RebootPolicy.IF_REQUIRED,
        scheduleAt: undefined,
      },
    },
    {
      name: 'names scheduled',
      model: {
        ...base,
        mode: 'names' as const,
        reboot: 'always' as const,
        when: 'scheduled' as const,
      },
      want: {
        mode: InstallMode.NAMES,
        names: ['openssl', 'curl'],
        autoremove: false,
        rebootPolicy: RebootPolicy.ALWAYS,
        scheduleAt: new Date(2026, 11, 24, 18, 5),
      },
    },
  ])('$name', ({ model, want }) => {
    expect(toInstallChoice(model, ['openssl', 'curl'])).toEqual(want);
  });
});

async function setup(data: Partial<InstallDialogData> = {}, maxNames = 500) {
  const ref = { close: vi.fn<(choice?: InstallChoice) => void>() };
  TestBed.configureTestingModule({
    providers: [
      { provide: DialogRef, useValue: ref },
      {
        provide: DIALOG_DATA,
        useValue: {
          serverName: 'web-01',
          total: 3,
          security: 2,
          securityInfoAvailable: true,
          selectedNames: [],
          canReboot: true,
          ...data,
        } satisfies InstallDialogData,
      },
      {
        provide: UPDATES_SETTINGS,
        useValue: {
          ...DEFAULT_UPDATES_SETTINGS,
          install: { ...DEFAULT_UPDATES_SETTINGS.install, maxNames },
        },
      },
    ],
  });
  const fixture = TestBed.createComponent(InstallDialog);
  await fixture.whenStable();
  fixture.detectChanges();
  const el = fixture.nativeElement as HTMLElement;
  const settle = async () => {
    await fixture.whenStable();
    fixture.detectChanges();
  };
  const radio = (title: string) =>
    [...el.querySelectorAll<HTMLLabelElement>('label.z-option')]
      .find((l) => l.textContent?.includes(title))!
      .querySelector<HTMLInputElement>('input[type=radio]')!;
  const button = (text: string) =>
    [...el.querySelectorAll('button')].find((b) => b.textContent?.trim() === text)!;
  const submitForm = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit'));
    await settle();
  };
  return { fixture, el, ref, settle, radio, button, submitForm };
}

describe('InstallDialog', () => {
  it('starts all updates right away by default', async () => {
    const { ref, el, submitForm } = await setup();
    expect(el.querySelector('h2')?.textContent).toContain(D.titel('web-01'));
    await submitForm();
    expect(ref.close).toHaveBeenCalledWith({
      mode: InstallMode.ALL,
      names: [],
      autoremove: false,
      rebootPolicy: RebootPolicy.NEVER,
      scheduleAt: undefined,
    });
  });

  it('preselects the table selection and locks unavailable options', async () => {
    const { radio } = await setup({
      selectedNames: ['openssl'],
      securityInfoAvailable: false,
      canReboot: false,
    });
    expect(radio(D.modusAuswahl).checked).toBe(true);
    expect(radio(D.modusSicherheit).disabled).toBe(true);
    expect(radio(D.neustartWennNoetig).disabled).toBe(true);
    expect(radio(D.neustartImmer).disabled).toBe(true);
    expect(radio(D.neustartNie).disabled).toBe(false);
  });

  it('locks "selected packages" without a selection', async () => {
    const { radio } = await setup();
    expect(radio(D.modusAuswahl).disabled).toBe(true);
  });

  it('schedules with a reboot policy and validates the start time', async () => {
    const { el, ref, radio, button, settle, submitForm } = await setup({
      selectedNames: ['openssl', 'curl'],
    });
    radio(D.neustartWennNoetig).click();
    button(D.geplant).click();
    await settle();
    const input = el.querySelector<HTMLInputElement>('#install-schedule')!;
    input.value = '2000-01-01T00:00';
    input.dispatchEvent(new Event('input'));
    await submitForm();
    expect(ref.close).not.toHaveBeenCalled();
    expect(el.textContent).toContain(D.startzeitVergangen(1));

    const at = new Date(Date.now() + 2 * 3600_000);
    at.setSeconds(0, 0);
    input.value = toLocalInputValue(at);
    input.dispatchEvent(new Event('input'));
    await submitForm();
    expect(ref.close).toHaveBeenCalledWith({
      mode: InstallMode.NAMES,
      names: ['openssl', 'curl'],
      autoremove: false,
      rebootPolicy: RebootPolicy.IF_REQUIRED,
      scheduleAt: at,
    });
  });

  it('refuses more names than allowed', async () => {
    const { el, ref, submitForm } = await setup({ selectedNames: ['a', 'b', 'c'] }, 2);
    expect(el.textContent).toContain(D.zuVieleNamen(2));
    await submitForm();
    expect(ref.close).not.toHaveBeenCalled();
  });
});
