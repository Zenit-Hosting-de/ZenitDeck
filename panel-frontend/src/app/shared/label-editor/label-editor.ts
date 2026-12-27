import {
  afterNextRender,
  ChangeDetectionStrategy,
  Component,
  ElementRef,
  inject,
  Injector,
  input,
  viewChild,
} from '@angular/core';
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
  private readonly host = inject<ElementRef<HTMLElement>>(ElementRef);
  private readonly injector = inject(Injector);
  private readonly addButton = viewChild('addButton', { read: ElementRef<HTMLButtonElement> });

  /** The label list of the caller's form. */
  readonly rows = input.required<FieldTree<LabelRow[]>>();

  protected readonly T = TEXTE.labels;
  protected readonly fieldError = fieldError;
  protected readonly idPrefix = `labels-${nextEditorId++}`;

  /** Appends an empty row and focuses its key input. */
  protected add(): void {
    const newIndex = this.rows()().value().length;
    this.rows()().value.update((rows) => [...rows, { key: '', value: '' }]);
    afterNextRender(
      () => this.host.nativeElement.querySelector<HTMLInputElement>(`#${this.idPrefix}-key-${newIndex}`)?.focus(),
      { injector: this.injector },
    );
  }

  /** Removes the row at `index` and keeps focus inside the editor. */
  protected remove(index: number): void {
    this.rows()().value.update((rows) => rows.filter((_, i) => i !== index));
    afterNextRender(
      () => {
        const buttons = this.host.nativeElement.querySelectorAll<HTMLButtonElement>(
          '.label-editor__remove',
        );
        if (buttons.length === 0) {
          this.addButton()?.nativeElement.focus();
          return;
        }
        buttons[Math.min(index, buttons.length - 1)]?.focus();
      },
      { injector: this.injector },
    );
  }
}
