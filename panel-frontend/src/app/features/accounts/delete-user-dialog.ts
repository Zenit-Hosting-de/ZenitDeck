import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, inject, signal } from '@angular/core';
import { FormField, form, submit, validate } from '@angular/forms/signals';
import {
  ZAlert,
  ZButton,
  ZCheckbox,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
} from 'zenit-ui';
import { fieldError } from '../../shared/forms';
import { TEXTE } from '../../i18n/texte';

/** What the delete dialog needs. */
export interface DeleteUserDialogData {
  readonly name: string;
}

/** The choice the dialog closes with; `undefined` when dismissed. */
export interface DeleteUserChoice {
  /** The typed name (equals the user name), sent as `confirm_name`. */
  readonly confirmName: string;
  readonly removeHome: boolean;
}

/**
 * Confirmation "Benutzer löschen?": the user name has to be typed exactly
 * (SECURITY.md 4.6, the panel checks `confirm_name` again) and removing the
 * home directory is an explicit opt-in. The caller sends the request through
 * the fresh-second-factor flow.
 */
@Component({
  selector: 'app-delete-user-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormField, ZAlert, ZButton, ZCheckbox, ZDialogActions, ZDialogLayout, ZField, ZInput],
  template: `
    <z-dialog [title]="L.titel(data.name)">
      <form id="delete-user-form" class="z-stack" novalidate (submit)="confirm($event)">
        <p class="body-sm">{{ L.text }}</p>
        <z-checkbox [formField]="deleteForm.removeHome">{{ L.home }}</z-checkbox>
        @if (model().removeHome) {
          <z-alert status="warning" icon="warning">{{ L.homeWarnung }}</z-alert>
        }
        <z-field
          [label]="L.feld"
          for="delete-user-name"
          [hint]="L.feldHinweis(data.name)"
          [error]="fieldError(deleteForm.confirmName())"
        >
          <input
            zInput
            mono
            id="delete-user-name"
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
          form="delete-user-form"
          [disabled]="model().confirmName !== data.name"
        >
          {{ L.bestaetigen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class DeleteUserDialog {
  protected readonly ref = inject<DialogRef<DeleteUserChoice>>(DialogRef);
  protected readonly data = inject<DeleteUserDialogData>(DIALOG_DATA);
  protected readonly L = TEXTE.accounts.loeschen;
  protected readonly fieldError = fieldError;

  protected readonly model = signal({ confirmName: '', removeHome: false });
  protected readonly deleteForm = form(this.model, (p) => {
    validate(p.confirmName, ({ value }) =>
      value() === this.data.name ? undefined : { kind: 'confirm', message: this.L.feldFalsch },
    );
  });

  protected confirm(event: Event): void {
    event.preventDefault();
    void submit(this.deleteForm, async () => {
      const m = this.model();
      this.ref.close({ confirmName: m.confirmName, removeHome: m.removeHome });
    });
  }
}
