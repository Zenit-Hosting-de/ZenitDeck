import { TestBed } from '@angular/core/testing';
import { settle, typeInto } from '../clusters/spec-helpers';
import { HelmApplyOptionsForm, defaultApplyOptions, toApplyOptions } from './apply-options';
import { DEFAULT_HELM_SETTINGS, HELM_SETTINGS } from './helm-settings';
import { TEXTE } from '../../i18n/texte';

describe('apply options', () => {
  it.each([
    {
      settings: {
        defaultWait: true,
        defaultAtomic: false,
        defaultTimeoutSeconds: 0,
        timeoutMaxSeconds: 3600,
      },
      expected: { wait: true, atomic: false, timeout: '' },
    },
    {
      settings: {
        defaultWait: false,
        defaultAtomic: true,
        defaultTimeoutSeconds: 300,
        timeoutMaxSeconds: 3600,
      },
      expected: { wait: false, atomic: true, timeout: '300' },
    },
  ])('defaults from $settings', ({ settings, expected }) => {
    expect(defaultApplyOptions(settings)).toEqual(expected);
  });

  it.each([
    {
      m: { wait: false, atomic: false, timeout: '' },
      expected: { wait: false, atomic: false, timeoutSeconds: 0 },
    },
    // Atomic implies waiting.
    {
      m: { wait: false, atomic: true, timeout: '60' },
      expected: { wait: true, atomic: true, timeoutSeconds: 60 },
    },
    { m: { wait: true, atomic: false, timeout: '9999' }, expected: undefined },
    { m: { wait: true, atomic: false, timeout: 'abc' }, expected: undefined },
  ])('converts $m', ({ m, expected }) => {
    expect(toApplyOptions(m, 3600)).toEqual(expected);
  });
});

describe('HelmApplyOptionsForm', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('locks wait while atomic is checked, hides atomic when disallowed, and validates timeout', async () => {
    TestBed.configureTestingModule({
      providers: [{ provide: HELM_SETTINGS, useValue: DEFAULT_HELM_SETTINGS }],
    });
    const fixture = TestBed.createComponent(HelmApplyOptionsForm);
    fixture.componentRef.setInput('value', { wait: false, atomic: false, timeout: '' });
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    const boxes = el.querySelectorAll<HTMLInputElement>('z-checkbox input[type="checkbox"]');
    expect(boxes).toHaveLength(2);
    boxes[1].click(); // check atomic
    await settle(fixture);
    expect(boxes[0].checked).toBe(true);
    expect(boxes[0].disabled).toBe(true);
    expect(fixture.componentInstance.value().atomic).toBe(true);

    typeInto(el.querySelector<HTMLInputElement>('input[inputmode="numeric"]')!, '99999');
    await settle(fixture);
    expect(el.textContent).toContain(
      TEXTE.helm.installation.zeitlimitUngueltig(DEFAULT_HELM_SETTINGS.apply.timeoutMaxSeconds),
    );

    fixture.componentRef.setInput('allowAtomic', false);
    await settle(fixture);
    expect(el.querySelectorAll('z-checkbox')).toHaveLength(1);
  });
});
