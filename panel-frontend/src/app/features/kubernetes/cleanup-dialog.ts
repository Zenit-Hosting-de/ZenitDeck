import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, inject } from '@angular/core';
import { ZButton, ZDialogActions, ZDialogLayout, ZToast } from 'zenit-ui';
import { PhCodeBlock } from '../../placeholders/code-block/code-block';
import { TEXTE } from '../../i18n/texte';

/** Input of {@link CleanupDialog}. */
export interface CleanupDialogData {
  /** Command that removes the cluster agent (DeleteK8sClusterResponse.cleanup_command). */
  readonly command: string;
}

/**
 * Shown after a cluster was removed from ZenitDeck: the Kubernetes objects
 * stay, so the dialog names the command that deletes the cluster agent.
 */
@Component({
  selector: 'app-k8s-cleanup-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [PhCodeBlock, ZButton, ZDialogActions, ZDialogLayout],
  template: `
    <z-dialog [title]="T.titel">
      <div class="z-stack">
        <p class="body-sm">{{ T.text }}</p>
        <app-ph-code-block
          [code]="data.command"
          [label]="T.befehlLabel"
          [copyLabel]="T.kopieren"
          [rows]="2"
          (copied)="copied()"
          (copyFailed)="copyFailed()"
        />
      </div>
      <ng-container zDialogActions>
        <button zBtn="primary" type="button" (click)="ref.close()">{{ T.fertig }}</button>
      </ng-container>
    </z-dialog>
  `,
})
export class CleanupDialog {
  protected readonly data = inject<CleanupDialogData>(DIALOG_DATA);
  protected readonly ref = inject<DialogRef<void>>(DialogRef);
  private readonly toast = inject(ZToast);
  protected readonly T = TEXTE.kubernetes.aufraeumen;

  protected copied(): void {
    this.toast.success(TEXTE.kubernetes.import.kopiert);
  }

  protected copyFailed(): void {
    this.toast.error(TEXTE.kubernetes.import.kopierenFehler);
  }
}
