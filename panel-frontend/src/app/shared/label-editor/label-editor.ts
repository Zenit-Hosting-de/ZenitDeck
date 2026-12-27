import { ChangeDetectionStrategy, Component, input } from '@angular/core';
import { FormField, type FieldTree } from '@angular/forms/signals';
import { ZButton, ZField, ZIcon, ZInput } from 'zenit-ui';
import { TEXTE } from '../../i18n/texte';
import { fieldError } from '../forms';
import type { LabelRow } from './labels';

let nextEditorId = 0;

/**
 * Edits a list of labels (key and value per row) that belongs to a Signal
 * Form of the caller. The caller owns model and schema (see
 * `labelRowsSchema`); this component only renders the rows and adds or
 * removes entries through the field's value.
 */
@Component({
  selector: 'app-label-editor',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormField, ZButton, ZField, ZIcon, ZInput],
  templateUrl: './label-editor.html',
  styleUrl: './label-editor.scss',
})
export class LabelEditor {
  /** The label list of the caller's form. */
  readonly rows = input.required<FieldTree<LabelRow[]>>();

  protected readonly T = TEXTE.labels;
  protected readonly fieldError = fieldError;
  protected readonly idPrefix = `labels-${nextEditorId++}`;

  /** Appends an empty row. */
  protected add(): void {
    this.rows()().value.update((rows) => [...rows, { key: '', value: '' }]);
  }

  /** Removes the row at `index`. */
  protected remove(index: number): void {
    this.rows()().value.update((rows) => rows.filter((_, i) => i !== index));
  }
}
