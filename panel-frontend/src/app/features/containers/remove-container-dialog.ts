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

/** What the remove dialog needs. */
export interface RemoveContainerData {
  readonly name: string;
  /** True if the container runs (then "force" is preselected and required). */
  readonly running: boolean;
}

/** The choice the dialog closes with; `undefined` when dismissed. */
export interface RemoveContainerChoice {
  /** The typed name (equals the container name), sent as `confirm_name`. */
  readonly confirmName: string;
  readonly force: boolean;
  readonly removeVolumes: boolean;
}

/**
 * Confirmation "Container entfernen?": the container name has to be typed
 * exactly (SECURITY.md 4.6, the panel checks `confirm_name` again); force
 * and removing anonymous volumes are explicit opt-ins.
 */
@Component({
  selector: 'app-remove-container-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormField, ZAlert, ZButton, ZCheckbox, ZDialogActions, ZDialogLayout, ZField, ZInput],
  template: `
    <z-dialog [title]="L.titel(data.name)">
      <form id="remove-container-form" class="z-stack" novalidate (submit)="confirm($event)">
        <p class="body-sm">{{ L.text }}</p>
        <z-checkbox [formField]="removeForm.force">{{ L.erzwingen }}</z-checkbox>
        <z-checkbox [formField]="removeForm.removeVolumes">{{ L.volumes }}</z-checkbox>
        @if (model().removeVolumes) {
          <z-alert status="warning" icon="warning">{{ L.volumesWarnung }}</z-alert>
        }
        <z-field
          [label]="L.feld"
          for="remove-container-name"
          [hint]="L.feldHinweis(data.name)"
          [error]="fieldError(removeForm.confirmName())"
        >
          <input
            zInput
            mono
            id="remove-container-name"
            autocomplete="off"
            spellcheck="false"
            [placeholder]="data.name"
            [formField]="removeForm.confirmName"
          />
        </z-field>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ L.abbrechen }}</button>
        <button
          zBtn="danger"
          type="submit"
          form="remove-container-form"
          [disabled]="model().confirmName !== data.name"
        >
          {{ L.bestaetigen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class RemoveContainerDialog {
  protected readonly ref = inject<DialogRef<RemoveContainerChoice>>(DialogRef);
  protected readonly data = inject<RemoveContainerData>(DIALOG_DATA);
  protected readonly L = TEXTE.container.entfernen;
  protected readonly fieldError = fieldError;

  protected readonly model = signal({
    confirmName: '',
    force: this.data.running,
    removeVolumes: false,
  });
  protected readonly removeForm = form(this.model, (p) => {
    validate(p.confirmName, ({ value }) =>
      value() === this.data.name ? undefined : { kind: 'confirm', message: this.L.feldFalsch },
    );
  });

  protected confirm(event: Event): void {
    event.preventDefault();
    void submit(this.removeForm, async () => {
      const m = this.model();
      this.ref.close({
        confirmName: m.confirmName,
        force: m.force,
        removeVolumes: m.removeVolumes,
      });
    });
  }
}
