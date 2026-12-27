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
export interface DeleteGameserverData {
  readonly name: string;
}

/** The choice the dialog closes with; `undefined` when dismissed. */
export interface DeleteGameserverChoice {
  /** The typed name (equals the instance name), sent as `confirm_name`. */
  readonly confirmName: string;
  readonly removeData: boolean;
}

/**
 * Confirmation "Gameserver löschen?": the instance name has to be typed
 * exactly (SECURITY.md 4.6, the panel checks `confirm_name` again);
 * deleting the game data is an explicit opt-in.
 */
@Component({
  selector: 'app-delete-gameserver-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormField, ZAlert, ZButton, ZCheckbox, ZDialogActions, ZDialogLayout, ZField, ZInput],
  template: `
    <z-dialog [title]="L.titel(data.name)">
      <form id="delete-gameserver-form" class="z-stack" novalidate (submit)="confirm($event)">
        <p class="body-sm">{{ L.text }}</p>
        <z-checkbox [formField]="deleteForm.removeData">{{ L.daten }}</z-checkbox>
        @if (model().removeData) {
          <z-alert status="warning" icon="warning">{{ L.datenWarnung }}</z-alert>
        }
        <z-field
          [label]="L.feld"
          for="delete-gameserver-name"
          [hint]="L.feldHinweis(data.name)"
          [error]="fieldError(deleteForm.confirmName())"
        >
          <input
            zInput
            mono
            id="delete-gameserver-name"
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
          form="delete-gameserver-form"
          [disabled]="model().confirmName !== data.name"
        >
          {{ L.bestaetigen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class DeleteGameserverDialog {
  protected readonly ref = inject<DialogRef<DeleteGameserverChoice>>(DialogRef);
  protected readonly data = inject<DeleteGameserverData>(DIALOG_DATA);
  protected readonly L = TEXTE.gameserver.loeschen;
  protected readonly fieldError = fieldError;

  protected readonly model = signal({ confirmName: '', removeData: false });
  protected readonly deleteForm = form(this.model, (p) => {
    validate(p.confirmName, ({ value }) =>
      value() === this.data.name ? undefined : { kind: 'confirm', message: this.L.feldFalsch },
    );
  });

  protected confirm(event: Event): void {
    event.preventDefault();
    void submit(this.deleteForm, async () => {
      const m = this.model();
      this.ref.close({ confirmName: m.confirmName, removeData: m.removeData });
    });
  }
}
