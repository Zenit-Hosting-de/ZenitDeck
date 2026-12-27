import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, inject, signal } from '@angular/core';
import { FormField, form, maxLength, submit } from '@angular/forms/signals';
import { ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput } from 'zenit-ui';
import type { Alert } from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { fieldError } from '../../shared/forms';
import { AlertsApi } from './alerts-api';
import { alertsError } from './alerts-errors';
import { ALERTS_SETTINGS } from './alerts-settings';
import { TEXTE } from '../../i18n/texte';

/** Data of {@link AckDialog}. */
export interface AckDialogData {
  readonly alert: Alert;
}

/**
 * "Alarm bestätigen" with an optional comment. Calls AcknowledgeAlert itself
 * and closes with the updated alert; dismissing closes with `undefined`.
 */
@Component({
  selector: 'app-ack-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormField, ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput],
  template: `
    <z-dialog [title]="T.titel(ruleName)">
      <form id="ack-form" class="z-stack" novalidate (submit)="save($event)">
        <p class="body-sm">{{ T.text }}</p>
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="T.fehlerTitel(ruleName)">
            {{ e.message }}
            @if (e.detail) {
              <span class="z-mono">{{ e.detail }}</span>
            }
          </z-alert>
        }
        <z-field
          [label]="T.kommentar"
          for="ack-comment"
          [hint]="T.kommentarHinweis"
          [error]="fieldError(ackForm.comment())"
        >
          <textarea zInput id="ack-comment" rows="3" [formField]="ackForm.comment"></textarea>
        </z-field>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="ack-form" [loading]="busy()">
          {{ T.knopf }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class AckDialog {
  protected readonly ref = inject<DialogRef<Alert>>(DialogRef);
  private readonly data = inject<AckDialogData>(DIALOG_DATA);
  private readonly api = inject(AlertsApi);
  private readonly settings = inject(ALERTS_SETTINGS);

  protected readonly T = TEXTE.alarme.bestaetigenDialog;
  protected readonly fieldError = fieldError;
  protected readonly ruleName = this.data.alert.ruleName;

  protected readonly model = signal({ comment: '' });
  protected readonly ackForm = form(this.model, (p) => {
    maxLength(p.comment, this.settings.commentMaxLength, {
      message: TEXTE.alarme.bestaetigenDialog.kommentarZuLang(this.settings.commentMaxLength),
    });
  });
  protected readonly busy = signal(false);
  protected readonly error = signal<ReturnType<typeof alertsError> | undefined>(undefined);

  protected save(event: Event): void {
    event.preventDefault();
    void submit(this.ackForm, async () => {
      this.busy.set(true);
      this.error.set(undefined);
      try {
        const alert = await this.api.acknowledge(this.data.alert.id, this.model().comment.trim());
        this.ref.close(alert ?? this.data.alert);
      } catch (err) {
        this.error.set(alertsError(err));
      } finally {
        this.busy.set(false);
      }
    });
  }
}
