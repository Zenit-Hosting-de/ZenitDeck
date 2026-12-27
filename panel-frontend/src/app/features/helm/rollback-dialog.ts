import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { ZAlert, ZButton, ZDialogActions, ZDialogLayout } from 'zenit-ui';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import {
  HelmApplyOptionsForm,
  defaultApplyOptions,
  toApplyOptions,
  type ApplyOptionsModel,
} from './apply-options';
import { HelmApi, type ReleaseRef } from './helm-api';
import { helmError, type HelmErrorView } from './helm-errors';
import { HELM_SETTINGS } from './helm-settings';
import { TEXTE } from '../../i18n/texte';

/** Input of {@link RollbackDialog}. */
export interface RollbackDialogData {
  readonly release: ReleaseRef;
  readonly revision: number;
}

/** Result of the dialog: the job id once the rollback started, else undefined. */
export type RollbackDialogResult = string | undefined;

/**
 * Dialog "<name> auf Revision n zurücksetzen?" with wait/atomic/timeout.
 * Starts the "helm.rollback" job and closes with its id.
 */
@Component({
  selector: 'app-helm-rollback-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [HelmApplyOptionsForm, ZAlert, ZButton, ZDialogActions, ZDialogLayout],
  template: `
    <z-dialog [title]="T.titel(data.release.name, data.revision)">
      <div class="z-stack">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="T.fehler">
            {{ e.message }}
            @if (e.detail) {
              <span class="mono-sm">{{ e.detail }}</span>
            }
          </z-alert>
        }
        <p class="body-sm">{{ T.text }}</p>
        <app-helm-apply-options [(value)]="options" [allowAtomic]="false" />
      </div>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ TH.abbrechen }}</button>
        <button
          zBtn="primary"
          type="button"
          [disabled]="!applyOptions()"
          [loading]="busy()"
          (click)="start()"
        >
          {{ T.bestaetigen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class RollbackDialog {
  protected readonly data = inject<RollbackDialogData>(DIALOG_DATA);
  protected readonly ref = inject<DialogRef<RollbackDialogResult>>(DialogRef);
  private readonly api = inject(HelmApi);
  private readonly stepUp = inject(StepUp);
  private readonly settings = inject(HELM_SETTINGS).apply;

  protected readonly T = TEXTE.helm.rollback;
  protected readonly TH = TEXTE.helm;
  protected readonly options = signal<ApplyOptionsModel>({
    ...defaultApplyOptions(this.settings),
    atomic: false,
  });
  protected readonly applyOptions = computed(() =>
    toApplyOptions(this.options(), this.settings.timeoutMaxSeconds),
  );
  protected readonly busy = signal(false);
  protected readonly error = signal<HelmErrorView | undefined>(undefined);

  async start(): Promise<void> {
    const options = this.applyOptions();
    if (!options) {
      return;
    }
    this.busy.set(true);
    this.error.set(undefined);
    try {
      const id = await this.stepUp.run(() =>
        this.api.rollback(this.data.release, this.data.revision, options),
      );
      this.ref.close(id);
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.error.set(helmError(err));
      }
    } finally {
      this.busy.set(false);
    }
  }
}
