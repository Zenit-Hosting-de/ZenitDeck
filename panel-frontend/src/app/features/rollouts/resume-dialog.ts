import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, inject, signal } from '@angular/core';
import { ZButton, ZCheckbox, ZDialogActions, ZDialogLayout } from 'zenit-ui';
import { TEXTE } from '../../i18n/texte';

/** What the resume dialog shows. */
export interface ResumeDialogData {
  readonly name: string;
  /** Failed steps; the retry option is offered only when there are some. */
  readonly failedSteps: number;
}

/** The choice the dialog closes with; `undefined` when it was dismissed. */
export interface ResumeChoice {
  readonly retryFailed: boolean;
}

/**
 * Confirmation "Rollout fortsetzen?" with the option to run the failed steps
 * again (preselected after a stop on failure).
 */
@Component({
  selector: 'app-resume-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZButton, ZCheckbox, ZDialogActions, ZDialogLayout],
  template: `
    <z-dialog [title]="T.titel(data.name)">
      <div class="z-stack">
        <p class="body-sm">{{ T.text }}</p>
        @if (data.failedSteps > 0) {
          <z-checkbox [(checked)]="retryFailed" ariaDescribedby="resume-retry-hint">
            {{ T.wiederholen }}
          </z-checkbox>
          <span id="resume-retry-hint" class="caption z-muted">{{
            T.wiederholenHinweis(data.failedSteps)
          }}</span>
        }
      </div>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button zBtn="primary" type="button" (click)="confirm()">{{ T.bestaetigen }}</button>
      </ng-container>
    </z-dialog>
  `,
})
export class ResumeDialog {
  protected readonly ref = inject<DialogRef<ResumeChoice>>(DialogRef);
  protected readonly data = inject<ResumeDialogData>(DIALOG_DATA);
  protected readonly T = TEXTE.rollouts.fortsetzenDialog;
  protected readonly retryFailed = signal(this.data.failedSteps > 0);

  protected confirm(): void {
    this.ref.close({ retryFailed: this.data.failedSteps > 0 && this.retryFailed() });
  }
}
