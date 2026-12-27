import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, inject, signal } from '@angular/core';
import { FormField, form, submit, validate } from '@angular/forms/signals';
import { ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput } from 'zenit-ui';
import { fieldError } from '../../shared/forms';
import { CLUSTERS_SETTINGS } from './clusters-settings';
import { fromLocalInput, reasonError, toLocalInput, untilError } from './maintenance-model';
import { TEXTE } from '../../i18n/texte';

/** What the maintenance dialog shows. */
export interface MaintenanceDialogData {
  readonly serverName: string;
  /** Current window when it is changed. */
  readonly until?: Date;
  readonly reason?: string;
}

/** The choice the dialog closes with; `undefined` when it was dismissed. */
export interface MaintenanceChoice {
  readonly until: Date;
  readonly reason: string;
}

/**
 * Dialog "Wartung für …": end of the window (local date and time, at most
 * `maintenance.maxDurationDays` ahead) and a required reason. Closes with a
 * {@link MaintenanceChoice}; the caller sends SetMaintenance.
 */
@Component({
  selector: 'app-maintenance-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormField, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput],
  template: `
    <z-dialog [title]="T.dialogTitel(data.serverName)">
      <form id="maintenance-form" class="z-stack" novalidate (submit)="confirm($event)">
        <p class="body-sm z-muted">{{ T.hinweis }}</p>
        <z-field
          [label]="T.ende"
          for="maintenance-until"
          [hint]="T.endeHinweis(timeZone)"
          [error]="fieldError(maintenanceForm.until())"
        >
          <input
            zInput
            mono
            id="maintenance-until"
            type="datetime-local"
            [min]="minValue"
            [formField]="maintenanceForm.until"
          />
        </z-field>
        <z-field
          [label]="T.grund"
          for="maintenance-reason"
          [hint]="T.grundHinweis"
          [error]="fieldError(maintenanceForm.reason())"
        >
          <textarea zInput id="maintenance-reason" [formField]="maintenanceForm.reason"></textarea>
        </z-field>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="maintenance-form">{{ T.speichern }}</button>
      </ng-container>
    </z-dialog>
  `,
})
export class MaintenanceDialog {
  protected readonly ref = inject<DialogRef<MaintenanceChoice>>(DialogRef);
  protected readonly data = inject<MaintenanceDialogData>(DIALOG_DATA);
  private readonly settings = inject(CLUSTERS_SETTINGS).maintenance;

  protected readonly T = TEXTE.cluster.wartung;
  protected readonly fieldError = fieldError;
  protected readonly timeZone = Intl.DateTimeFormat().resolvedOptions().timeZone;
  protected readonly minValue = toLocalInput(new Date());

  protected readonly model = signal({
    until: toLocalInput(
      this.data.until ?? new Date(Date.now() + this.settings.defaultDurationHours * 3_600_000),
    ),
    reason: this.data.reason ?? '',
  });

  protected readonly maintenanceForm = form(this.model, (p) => {
    validate(p.until, ({ value }) => {
      const message = untilError(value(), new Date(), this.settings.maxDurationDays);
      return message ? { kind: 'until', message } : undefined;
    });
    validate(p.reason, ({ value }) => {
      const message = reasonError(value(), this.settings.reasonMaxLength);
      return message ? { kind: 'reason', message } : undefined;
    });
  });

  protected confirm(event: Event): void {
    event.preventDefault();
    void submit(this.maintenanceForm, async () => {
      const until = fromLocalInput(this.model().until);
      if (until) {
        this.ref.close({ until, reason: this.model().reason.trim() });
      }
    });
  }
}
