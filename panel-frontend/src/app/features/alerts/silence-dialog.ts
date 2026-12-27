import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, inject, signal } from '@angular/core';
import { FormField, form, maxLength, submit, validate } from '@angular/forms/signals';
import { ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput, ZSelect } from 'zenit-ui';
import type { Alert, AlertSilence } from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { fieldError } from '../../shared/forms';
import { AlertsApi } from './alerts-api';
import { alertsError } from './alerts-errors';
import { ALERTS_SETTINGS } from './alerts-settings';
import { TEXTE } from '../../i18n/texte';

/** Data of {@link SilenceDialog}. */
export interface SilenceDialogData {
  readonly alert: Alert;
}

/** What a silence covers. */
export type SilenceTarget = 'ruleServer' | 'server' | 'rule';

/** Form model; `duration` is seconds as text or "custom" for `until`. */
export interface SilenceModel {
  target: SilenceTarget;
  duration: string;
  /** Value of a datetime-local input ("2026-12-08T10:00"), local time. */
  until: string;
  comment: string;
}

export const CUSTOM = 'custom';

/**
 * End of the silence for a model, or an error key:
 * `missing` (custom without time), `past`, `tooFar`.
 */
export function silenceEnd(
  model: Pick<SilenceModel, 'duration' | 'until'>,
  now: Date,
  maxDays: number,
): Date | 'missing' | 'past' | 'tooFar' {
  let end: Date;
  if (model.duration === CUSTOM) {
    if (!model.until) {
      return 'missing';
    }
    end = new Date(model.until);
    if (Number.isNaN(end.getTime())) {
      return 'missing';
    }
  } else {
    end = new Date(now.getTime() + Number(model.duration) * 1000);
  }
  if (end.getTime() <= now.getTime()) {
    return 'past';
  }
  if (end.getTime() > now.getTime() + maxDays * 86400_000) {
    return 'tooFar';
  }
  return end;
}

/**
 * "Alarm stummschalten": suppresses notifications of the alert's rule on its
 * server (or of the whole server / the rule everywhere) until a chosen time.
 * Calls SilenceAlerts itself and closes with the created silence.
 */
@Component({
  selector: 'app-silence-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormField, ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput, ZSelect],
  template: `
    <z-dialog [title]="T.titel(alert.ruleName)">
      <form id="silence-form" class="z-stack" novalidate (submit)="save($event)">
        <p class="body-sm">{{ T.text }}</p>
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="T.fehlerTitel(alert.ruleName)">
            {{ e.message }}
            @if (e.detail) {
              <span class="z-mono">{{ e.detail }}</span>
            }
          </z-alert>
        }
        <z-field [label]="T.umfang" for="silence-target">
          <z-select>
            <select id="silence-target" [formField]="silenceForm.target">
              <option value="ruleServer">
                {{ T.umfaenge.ruleServer(alert.ruleName, serverName) }}
              </option>
              <option value="server">{{ T.umfaenge.server(serverName) }}</option>
              <option value="rule">{{ T.umfaenge.rule(alert.ruleName) }}</option>
            </select>
          </z-select>
        </z-field>
        <z-field [label]="T.dauer" for="silence-duration">
          <z-select>
            <select id="silence-duration" [formField]="silenceForm.duration">
              @for (option of durations; track option.value) {
                <option [value]="option.value">{{ option.label }}</option>
              }
              <option [value]="custom">{{ T.benutzerdefiniert }}</option>
            </select>
          </z-select>
        </z-field>
        @if (model().duration === custom) {
          <z-field
            [label]="T.bis"
            for="silence-until"
            [hint]="T.bisHinweis"
            [error]="fieldError(silenceForm.until())"
          >
            <input
              zInput
              id="silence-until"
              type="datetime-local"
              [formField]="silenceForm.until"
            />
          </z-field>
        }
        <z-field
          [label]="T.kommentar"
          for="silence-comment"
          [hint]="T.kommentarHinweis"
          [error]="fieldError(silenceForm.comment())"
        >
          <textarea
            zInput
            id="silence-comment"
            rows="2"
            [formField]="silenceForm.comment"
          ></textarea>
        </z-field>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="silence-form" [loading]="busy()">
          {{ T.knopf }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class SilenceDialog {
  protected readonly ref = inject<DialogRef<AlertSilence>>(DialogRef);
  private readonly api = inject(AlertsApi);
  private readonly settings = inject(ALERTS_SETTINGS);

  protected readonly alert = inject<SilenceDialogData>(DIALOG_DATA).alert;
  protected readonly serverName = this.alert.serverName || this.alert.serverId;
  protected readonly T = TEXTE.alarme.stummDialog;
  protected readonly fieldError = fieldError;
  protected readonly custom = CUSTOM;
  protected readonly durations = this.settings.silenceDurationsSeconds.map((s) => ({
    value: String(s),
    label: TEXTE.alarme.stummDialog.dauern[s] ?? TEXTE.alarme.stummDialog.dauerSekunden(s),
  }));

  protected readonly model = signal<SilenceModel>({
    target: 'ruleServer',
    duration: String(this.settings.silenceDefaultSeconds),
    until: '',
    comment: '',
  });
  protected readonly silenceForm = form(this.model, (p) => {
    const S = TEXTE.alarme.stummDialog;
    const maxDays = this.settings.silenceMaxDays;
    validate(p.until, ({ valueOf }) => {
      const end = silenceEnd(
        { duration: valueOf(p.duration), until: valueOf(p.until) },
        new Date(),
        maxDays,
      );
      if (end === 'missing') {
        return { kind: 'silenceMissing', message: S.bisFehlt };
      }
      if (end === 'past') {
        return { kind: 'silencePast', message: S.bisVergangen };
      }
      if (end === 'tooFar') {
        return { kind: 'silenceTooFar', message: S.bisZuWeit(maxDays) };
      }
      return undefined;
    });
    maxLength(p.comment, this.settings.commentMaxLength, {
      message: TEXTE.alarme.bestaetigenDialog.kommentarZuLang(this.settings.commentMaxLength),
    });
  });
  protected readonly busy = signal(false);
  protected readonly error = signal<ReturnType<typeof alertsError> | undefined>(undefined);

  protected save(event: Event): void {
    event.preventDefault();
    void submit(this.silenceForm, async () => {
      const model = this.model();
      const end = silenceEnd(model, new Date(), this.settings.silenceMaxDays);
      if (!(end instanceof Date)) {
        return;
      }
      this.busy.set(true);
      this.error.set(undefined);
      try {
        const silence = await this.api.silence({
          ruleId: model.target === 'server' ? '' : this.alert.ruleId,
          serverId: model.target === 'rule' ? '' : this.alert.serverId,
          until: end,
          comment: model.comment.trim(),
        });
        this.ref.close(silence);
      } catch (err) {
        this.error.set(alertsError(err));
      } finally {
        this.busy.set(false);
      }
    });
  }
}
