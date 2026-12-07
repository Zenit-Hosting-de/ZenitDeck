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
      };
    });
  }

  it.each([
    { name: 'empty list', rows: [] },
    { name: 'plain labels', rows: [{ key: 'env', value: 'prod' }, { key: 'zenit.de/team', value: '' }] },
  ])('accepts $name', ({ rows }) => {
    expect(validate(rows).valid).toBe(true);
  });

  it.each([
    { name: 'missing key', key: '', want: TEXTE.labels.schluesselFehlt },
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

  it('rejects duplicate keys on the list', () => {
    const result = validate([
      { key: 'env', value: 'a' },
      { key: 'env', value: 'b' },
    ]);
    expect(result.valid).toBe(false);
    expect(result.rootErrors).toEqual([TEXTE.labels.doppelt('env')]);
  });
});
