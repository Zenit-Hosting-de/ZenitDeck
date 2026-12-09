import { Injectable, inject } from '@angular/core';
import { firstValueFrom } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import type { UpdateAgentsResponse } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import {
  AgentUpdateDialog,
  type AgentUpdateChoice,
  type AgentUpdateDialogData,
  type AgentUpdateServer,
} from './agent-update-dialog';
import { UpdatesApi } from './updates-api';
import { updatesError } from './updates-errors';
import { TEXTE } from '../../i18n/texte';

/** Numbers of an UpdateAgents answer. */
export function agentUpdateCounts(res: UpdateAgentsResponse): { jobs: number; skipped: number } {
  const jobs = res.targets.filter((t) => t.jobId !== '').length;
  return { jobs, skipped: res.targets.length - jobs };
}

/**
 * "Agent aktualisieren" for one or several servers: opens the
 * {@link AgentUpdateDialog}, sends UpdateAgents (through {@link StepUp}, so a
 * downgrade asks for a fresh second factor when the panel demands it) and
 * reports the outcome as a toast. Resolves with the panel's answer, or
 * `undefined` when the dialog was dismissed or the call failed.
 */
@Injectable({ providedIn: 'root' })
export class AgentUpdateFlow {
  private readonly api = inject(UpdatesApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly stepUp = inject(StepUp);

  async run(servers: readonly AgentUpdateServer[]): Promise<UpdateAgentsResponse | undefined> {
    if (servers.length === 0) {
      return undefined;
    }
    const ref = this.dialog.open<AgentUpdateChoice, AgentUpdateDialogData>(AgentUpdateDialog, {
      data: { servers },
    });
    const choice = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (!choice) {
      return undefined;
    }
    const A = TEXTE.updates.agent;
    try {
      const res = await this.stepUp.run(() =>
        this.api.updateAgents(
          servers.map((s) => s.id),
          choice.version,
          choice.allowDowngrade,
        ),
      );
      const { jobs, skipped } = agentUpdateCounts(res);
      if (jobs > 0) {
        this.toast.success(A.gestartet(jobs, skipped));
      } else {
        const reason = res.targets.find((t) => t.skippedReason)?.skippedReason ?? '';
        if (reason) {
          this.toast.error(A.uebersprungenGrund(reason), { title: A.nichtsGestartet });
        } else {
          this.toast.error(A.nichtsGestartet);
        }
      }
      return res;
    } catch (err) {
      const message =
        err instanceof StepUpCanceledError
          ? TEXTE.updates.fehler.zweiterFaktor
          : updatesErrorText(err);
      this.toast.error(message, { title: A.fehler });
      return undefined;
    }
  }
}

/** Error message with the panel's detail when it explains a precondition (e.g. unknown version). */
function updatesErrorText(err: unknown): string {
  const view = updatesError(err);
  return view.kind === 'precondition' || view.kind === 'invalid'
    ? `${view.message} ${view.detail}`.trim()
    : view.message;
}
