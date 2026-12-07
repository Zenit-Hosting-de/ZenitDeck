import {
  applyEach,
  maxLength,
  pattern,
  required,
  schema,
  validate,
  type Schema,
} from '@angular/forms/signals';
import type { AppSettings } from '../../core/settings/app-settings';
import { TEXTE } from '../../i18n/texte';
import { duplicateKey, LABEL_KEY_PATTERN, type LabelRow } from './labels';

/**
 * Validation of a label list for Signal Forms: every key is required, matches
 * {@link LABEL_KEY_PATTERN} and stays within the configured lengths, and no key
 * occurs twice. The duplicate error sits on the list itself.
 */
export function labelRowsSchema(settings: AppSettings): Schema<LabelRow[]> {
  return schema<LabelRow[]>((rows) => {
    applyEach(rows, (row) => {
      required(row.key, { message: TEXTE.labels.schluesselFehlt });
      pattern(row.key, LABEL_KEY_PATTERN, { message: TEXTE.labels.schluesselFormat });
      maxLength(row.key, settings.labelKeyMaxLength, {
        message: TEXTE.labels.zuLang(settings.labelKeyMaxLength),
      });
      maxLength(row.value, settings.labelValueMaxLength, {
        message: TEXTE.labels.zuLang(settings.labelValueMaxLength),
      });
    });
    validate(rows, ({ value }) => {
      const duplicate = duplicateKey(value());
      return duplicate
        ? { kind: 'duplicateLabelKey', message: TEXTE.labels.doppelt(duplicate) }
        : undefined;
    });
  });
}
