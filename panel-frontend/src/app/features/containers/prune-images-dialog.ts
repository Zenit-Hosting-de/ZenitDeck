import { DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, inject, signal } from '@angular/core';
import { ZButton, ZDialogActions, ZDialogLayout, ZSegment, type ZSegmentOption } from 'zenit-ui';
import { TEXTE } from '../../i18n/texte';

/** Closes with `{ all }` on confirmation, `undefined` when dismissed. */
export interface PruneChoice {
  /** Also remove tagged images no container uses. */
  readonly all: boolean;
}

/** Confirmation of "Images aufräumen" with the choice dangling only / all unused. */
@Component({
  selector: 'app-prune-images-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZButton, ZDialogActions, ZDialogLayout, ZSegment],
  template: `
    <z-dialog [title]="T.aufraeumenTitel">
      <div class="z-stack">
        <p class="body-sm">{{ T.aufraeumenText }}</p>
        <z-segment [options]="options" [(value)]="mode" [ariaLabel]="T.aufraeumen" />
      </div>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button zBtn="danger" type="button" (click)="ref.close({ all: mode() === 'all' })">
          {{ T.aufraeumen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class PruneImagesDialog {
  protected readonly ref = inject<DialogRef<PruneChoice>>(DialogRef);
  protected readonly T = TEXTE.container.images;
  protected readonly options: ZSegmentOption[] = [
    { value: 'dangling', label: TEXTE.container.images.aufraeumenDangling },
    { value: 'all', label: TEXTE.container.images.aufraeumenAlle },
  ];
  protected readonly mode = signal('dangling');
}
