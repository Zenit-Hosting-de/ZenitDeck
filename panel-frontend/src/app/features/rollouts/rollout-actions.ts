import { Injectable, inject } from '@angular/core';
import { firstValueFrom } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import type { Rollout } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { apiErrorText } from './api-errors';
import { ResumeDialog, type ResumeChoice, type ResumeDialogData } from './resume-dialog';
import { rolloutName } from './rollout-view';
import { RolloutsApi } from './rollouts-api';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.rollouts;

/**
 * Pause, resume and abort of a rollout with their confirmations, the
 * step-up for a fresh second factor (reboot rollouts) and the toasts.
 * Every method resolves with the changed rollout, or `undefined` when the
 * user canceled or the call failed (the error is shown as a toast).
 */
@Injectable({ providedIn: 'root' })
export class RolloutActions {
  private readonly api = inject(RolloutsApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly stepUp = inject(StepUp);

  async pause(rollout: Rollout): Promise<Rollout | undefined> {
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: T.pausierenTitel,
        body: T.pausierenText,
        confirmLabel: T.pausieren,
        cancelLabel: T.behalten,
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return undefined;
    }
    return this.call(() => this.api.pauseRollout(rollout.id), T.pausiert);
  }

  async resume(rollout: Rollout): Promise<Rollout | undefined> {
    const ref = this.dialog.open<ResumeChoice, ResumeDialogData>(ResumeDialog, {
      data: { name: rolloutName(rollout), failedSteps: rollout.stepsFailed },
    });
    const choice = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (!choice) {
      return undefined;
    }
    return this.call(() => this.api.resumeRollout(rollout.id, choice.retryFailed), T.fortgesetzt);
  }

  async abort(rollout: Rollout): Promise<Rollout | undefined> {
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: T.abbrechenTitel(rolloutName(rollout)),
        body: T.abbrechenText,
        confirmLabel: T.abbrechenBestaetigen,
        cancelLabel: T.behalten,
        danger: true,
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return undefined;
    }
    return this.call(() => this.api.abortRollout(rollout.id), T.abgebrochen);
  }

  private async call(action: () => Promise<Rollout>, success: string): Promise<Rollout | undefined> {
    try {
      const result = await this.stepUp.run(action);
      this.toast.success(success);
      return result;
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.toast.error(apiErrorText(err), { title: T.aktionFehlerTitel });
      }
      return undefined;
    }
  }
}
