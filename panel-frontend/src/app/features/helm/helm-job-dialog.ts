import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, inject, signal } from '@angular/core';
import { ZButton, ZDialogActions, ZDialogLayout } from 'zenit-ui';
import type { JobState } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { JobProgress } from '../updates/job-progress';
import { TEXTE } from '../../i18n/texte';

/** Input of {@link HelmJobDialog}. */
export interface HelmJobDialogData {
  readonly title: string;
  readonly jobId: string;
}

/**
 * Live progress of a Helm job (install, upgrade, rollback, uninstall, index
 * refresh) in a dialog, through `app-job-progress` (UpdateService.WatchJob).
 * Closes with the final job state, or undefined while it still runs.
 */
@Component({
  selector: 'app-helm-job-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [JobProgress, ZButton, ZDialogActions, ZDialogLayout],
  template: `
    <z-dialog [title]="data.title">
      <app-job-progress
        [jobId]="data.jobId"
        [canWrite]="true"
        (finished)="state.set($event)"
        (closed)="close()"
      />
      <ng-container zDialogActions>
        <button zBtn="secondary" type="button" (click)="close()">{{ T.fertig }}</button>
      </ng-container>
    </z-dialog>
  `,
})
export class HelmJobDialog {
  protected readonly data = inject<HelmJobDialogData>(DIALOG_DATA);
  private readonly ref = inject<DialogRef<JobState | undefined>>(DialogRef);
  protected readonly T = TEXTE.helm;
  protected readonly state = signal<JobState | undefined>(undefined);

  protected close(): void {
    this.ref.close(this.state());
  }
}
