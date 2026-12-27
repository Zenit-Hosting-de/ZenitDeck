import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, inject, signal } from '@angular/core';
import { FormField, form, submit, validate } from '@angular/forms/signals';
import { ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput } from 'zenit-ui';
import { fieldError } from '../../shared/forms';
import { TEXTE } from '../../i18n/texte';

/** Closes with the typed name (equals the stack name) or `undefined`. */
@Component({
  selector: 'app-delete-stack-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormField, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput],
  template: `
    <z-dialog [title]="L.titel(data.name)">
      <form id="delete-stack-form" class="z-stack" novalidate (submit)="confirm($event)">
        <p class="body-sm">{{ L.text }}</p>
        <z-field
          [label]="L.feld"
          for="delete-stack-name"
          [hint]="L.feldHinweis(data.name)"
          [error]="fieldError(deleteForm.confirmName())"
        >
          <input
            zInput
            mono
            id="delete-stack-name"
            autocomplete="off"
            spellcheck="false"
            [placeholder]="data.name"
            [formField]="deleteForm.confirmName"
          />
        </z-field>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ L.abbrechen }}</button>
        <button
          zBtn="danger"
          type="submit"
          form="delete-stack-form"
          [disabled]="model().confirmName !== data.name"
        >
          {{ L.bestaetigen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class DeleteStackDialog {
  protected readonly ref = inject<DialogRef<string>>(DialogRef);
  protected readonly data = inject<{ name: string }>(DIALOG_DATA);
  protected readonly L = TEXTE.compose.loeschen;
  protected readonly fieldError = fieldError;
  protected readonly model = signal({ confirmName: '' });
  protected readonly deleteForm = form(this.model, (p) => {
    validate(p.confirmName, ({ value }) =>
      value() === this.data.name ? undefined : { kind: 'confirm', message: this.L.feldFalsch },
    );
  });

  protected confirm(event: Event): void {
    event.preventDefault();
    void submit(this.deleteForm, async () => {
      this.ref.close(this.model().confirmName);
    });
  }
}
