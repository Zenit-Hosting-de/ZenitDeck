import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput } from 'zenit-ui';
import { K8S_EXPLORER_SETTINGS } from './k8s-explorer-settings';
import { TEXTE } from '../../i18n/texte';

/** Input of {@link ScaleDialog}. */
export interface ScaleDialogData {
  readonly name: string;
  /** Current `spec.replicas`; undefined when unknown. */
  readonly current: number | undefined;
}

/** Parses the replica field: an integer from 0 to max, else undefined. */
export function parseReplicas(text: string, max: number): number | undefined {
  const v = text.trim();
  if (!/^\d+$/.test(v)) {
    return undefined;
  }
  const n = Number(v);
  return n <= max ? n : undefined;
}

/**
 * Dialog "<name> skalieren": the new replica count (0 to `scaleMax`).
 * Closes with the number, or undefined when cancelled.
 */
@Component({
  selector: 'app-k8s-scale-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput],
  template: `
    <z-dialog [title]="T.titel(data.name)">
      <form id="k8s-scale-form" class="z-stack" novalidate (submit)="confirm($event)">
        <p class="body-sm">{{ T.text }}</p>
        <z-field
          [label]="T.anzahl"
          for="k8s-scale-replicas"
          [hint]="T.hinweis(currentText, max)"
          [error]="touched() && replicas() === undefined ? T.ungueltig(max) : ''"
        >
          <input
            zInput
            mono
            id="k8s-scale-replicas"
            inputmode="numeric"
            autocomplete="off"
            [value]="text()"
            (input)="text.set($any($event.target).value)"
            (blur)="touched.set(true)"
          />
        </z-field>
        @if (replicas() === 0) {
          <z-alert status="warning" icon="warning">{{ T.null }}</z-alert>
        }
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ TX.abbrechen }}</button>
        <button
          zBtn="primary"
          type="submit"
          form="k8s-scale-form"
          [disabled]="replicas() === undefined || replicas() === data.current"
        >
          {{ T.bestaetigen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class ScaleDialog {
  protected readonly data = inject<ScaleDialogData>(DIALOG_DATA);
  protected readonly ref = inject<DialogRef<number>>(DialogRef);
  protected readonly max = inject(K8S_EXPLORER_SETTINGS).scaleMax;
  protected readonly T = TEXTE.k8sExplorer.skalieren;
  protected readonly TX = TEXTE.k8sExplorer;
  protected readonly currentText =
    this.data.current === undefined ? TEXTE.k8sExplorer.unbekannt : String(this.data.current);

  protected readonly text = signal(
    this.data.current === undefined ? '1' : String(this.data.current),
  );
  protected readonly touched = signal(false);
  protected readonly replicas = computed(() => parseReplicas(this.text(), this.max));

  protected confirm(event: Event): void {
    event.preventDefault();
    this.touched.set(true);
    const n = this.replicas();
    if (n !== undefined) {
      this.ref.close(n);
    }
  }
}
