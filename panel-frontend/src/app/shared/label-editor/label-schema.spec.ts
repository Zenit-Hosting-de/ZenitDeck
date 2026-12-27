import { signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { form } from '@angular/forms/signals';
import { DEFAULT_APP_SETTINGS } from '../../core/settings/app-settings';
import { TEXTE } from '../../i18n/texte';
import { labelRowsSchema } from './label-schema';
import type { LabelRow } from './labels';

describe('labelRowsSchema', () => {
  function validate(rows: LabelRow[]) {
    return TestBed.runInInjectionContext(() => {
      const f = form(signal(rows), labelRowsSchema(DEFAULT_APP_SETTINGS));
      return {
        valid: f().valid(),
        rootErrors: f().errors().map((e) => e.message),
        keyErrors: rows.map((_, i) => f[i]?.key().errors().map((e) => e.message) ?? []),
        valueErrors: rows.map((_, i) => f[i]?.value().errors().map((e) => e.message) ?? []),
      };
    });
  }

  it.each([
    { name: 'empty list', rows: [] },
    { name: 'plain labels', rows: [{ key: 'env', value: 'prod' }, { key: 'zenit.de/team', value: '' }] },
    {
      name: 'exact maximum key and value lengths',
      rows: [
        {
          key: 'a'.repeat(DEFAULT_APP_SETTINGS.labelKeyMaxLength),
          value: 'v'.repeat(DEFAULT_APP_SETTINGS.labelValueMaxLength),
        },
      ],
    },
  ])('accepts $name', ({ rows }) => {
    expect(validate(rows).valid).toBe(true);
  });

  it.each([
    { name: 'missing key', key: '', want: TEXTE.labels.schluesselFehlt },
    { name: 'whitespace-only key', key: '   ', want: TEXTE.labels.schluesselFormat },
    { name: 'upper case key', key: 'Env', want: TEXTE.labels.schluesselFormat },
    { name: 'key ending with a dash', key: 'env-', want: TEXTE.labels.schluesselFormat },
    {
      name: 'overlong key',
      key: 'a'.repeat(DEFAULT_APP_SETTINGS.labelKeyMaxLength + 1),
      want: TEXTE.labels.zuLang(DEFAULT_APP_SETTINGS.labelKeyMaxLength),
    },
  ])('rejects a $name', ({ key, want }) => {
    const result = validate([{ key, value: 'x' }]);
    expect(result.valid).toBe(false);
    expect(result.keyErrors[0]).toContain(want);
  });

  it('rejects an overlong value', () => {
    const result = validate([
      { key: 'env', value: 'v'.repeat(DEFAULT_APP_SETTINGS.labelValueMaxLength + 1) },
    ]);
    expect(result.valid).toBe(false);
    expect(result.valueErrors[0]).toContain(TEXTE.labels.zuLang(DEFAULT_APP_SETTINGS.labelValueMaxLength));
  });

  it('rejects duplicate keys on the list', () => {
    const result = validate([
      { key: 'env', value: 'a' },
      { key: 'env', value: 'b' },
    ]);
    expect(result.valid).toBe(false);
    expect(result.rootErrors).toEqual([TEXTE.labels.doppelt('env')]);
  });
});
