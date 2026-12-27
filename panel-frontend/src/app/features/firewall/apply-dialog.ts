import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { FormField, form, schema, submit, validate } from '@angular/forms/signals';
import { Code } from '@connectrpc/connect';
import { ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput, ZSelect } from 'zenit-ui';
import type {
  ApplyFirewallResponse,
  PlanFirewallResponse,
} from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { errorCode, errorMessage, isSessionExpired } from '../../core/api/errors';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { Session } from '../../core/auth/session';
import { fieldError } from '../../shared/forms';
import { StepUp } from '../../shared/step-up/step-up';
import { FirewallApi, type FirewallSource } from './firewall-api';
import { firewallError, type FirewallErrorView } from './firewall-errors';
import { diffSummary, formatSeconds, toWarningViews } from './firewall-model';
import { FIREWALL_SETTINGS } from './firewall-settings';
import { TEXTE } from '../../i18n/texte';

/** What the apply dialog applies. */
export interface ApplyDialogData {
  readonly serverId: string;
  readonly serverName: string;
  /** The planned ruleset or template. */
  readonly source: FirewallSource;
  /** Plan of exactly this source (PlanFirewall). */
  readonly plan: PlanFirewallResponse;
  /** `ruleset_hash` of GetFirewall the draft was based on; empty skips the check. */
  readonly expectedCurrentHash: string;
}

/** Form model of the apply dialog. */
export interface ApplyModel {
  /** Rollback timeout in seconds, as the select value. */
  rollback: string;
  confirmName: string;
  code: string;
}

/**
 * Confirms a firewall change (SECURITY.md 4.3/4.6): rollback timeout,
 * explanation of the automatic rollback and, when the plan has warnings,
 * the typed server name plus a fresh TOTP code (verified with
 * AuthService.VerifyTotp right before ApplyFirewall, `force` set). Starts the
 * apply itself, so errors stay in the dialog, and closes with the
 * {@link ApplyFirewallResponse}. A panel answer "fresh second factor
 * required" (window passed meanwhile) opens the step-up prompt once.
 */
@Component({
  selector: 'app-firewall-apply-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormField, ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput, ZSelect],
  template: `
    <z-dialog [title]="title">
      <form id="fw-apply-form" class="z-stack" novalidate (submit)="apply($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="T.fehlerTitel" data-testid="apply-error">
            {{ e.message }}
            @if (e.detail) {
              <div class="mono-sm">{{ e.detail }}</div>
            }
          </z-alert>
        } @else if (warnings.length > 0) {
          <z-alert
            status="danger"
            icon="gpp_bad"
            [title]="T.warnungenTitel"
            data-testid="apply-warnings"
          >
            <ul class="fw-warnings">
              @for (w of warnings; track $index) {
                <li>
                  {{ w.text }} <span class="z-mono">{{ w.port }}</span>
                  <span class="caption">({{ w.source }})</span>
                </li>
              }
            </ul>
          </z-alert>
        }
        @if (summary) {
          <p class="body-sm">{{ T.zusammenfassung(summary) }}</p>
        }
        <p class="body-sm" data-testid="rollback-explanation">{{ T.erklaerung }}</p>
        <z-field [label]="T.rollback" for="fw-apply-rollback" [hint]="T.rollbackHinweis">
          <z-select>
            <select id="fw-apply-rollback" [formField]="applyForm.rollback">
              @for (o of rollbackOptions; track o.value) {
                <option [value]="o.value">{{ o.label }}</option>
              }
            </select>
          </z-select>
        </z-field>
        @if (needsConfirmation) {
          <z-field
            [label]="T.name"
            for="fw-apply-name"
            [hint]="T.nameHinweis(data.serverName)"
            [error]="fieldError(applyForm.confirmName())"
          >
            <input
              zInput
              mono
              id="fw-apply-name"
              autocomplete="off"
              spellcheck="false"
              [placeholder]="data.serverName"
              [formField]="applyForm.confirmName"
            />
          </z-field>
          <z-field
            [label]="T.totp"
            for="fw-apply-totp"
            [hint]="T.totpHinweis"
            [error]="fieldError(applyForm.code())"
          >
            <input
              zInput
              mono
              id="fw-apply-totp"
              inputmode="numeric"
              autocomplete="one-time-code"
              spellcheck="false"
              [formField]="applyForm.code"
            />
          </z-field>
        }
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button
          [zBtn]="needsConfirmation ? 'danger' : 'primary'"
          type="submit"
          form="fw-apply-form"
          data-testid="apply-confirm"
          [loading]="busy()"
        >
          {{ needsConfirmation ? T.trotzdemAnwenden : T.anwenden }}
        </button>
      </ng-container>
    </z-dialog>
  `,
  styles: `
    .fw-warnings {
      margin: 0;
      padding-inline-start: var(--space-5);
    }
  `,
})
export class ApplyDialog {
  protected readonly ref = inject<DialogRef<ApplyFirewallResponse>>(DialogRef);
  protected readonly data = inject<ApplyDialogData>(DIALOG_DATA);
  private readonly api = inject(FirewallApi);
  private readonly session = inject(Session);
  private readonly redirect = inject(AuthRedirect);
  private readonly stepUp = inject(StepUp);
  private readonly settings = inject(FIREWALL_SETTINGS);
  private readonly codePattern = new RegExp(this.settings.totpPattern);

  protected readonly T = TEXTE.firewall.anwendenDialog;
  protected readonly fieldError = fieldError;
  protected readonly title = this.data.source.templateName
    ? TEXTE.firewall.anwendenDialog.titelVorlage(
        this.data.source.templateName,
        this.data.serverName,
      )
    : TEXTE.firewall.anwendenDialog.titel(this.data.serverName);
  protected readonly warnings = toWarningViews(this.data.plan.warnings);
  protected readonly summary = diffSummary(this.data.plan.diff);
  protected readonly rollbackOptions = this.settings.rollbackOptionsSeconds.map((s) => ({
    value: String(s),
    label: formatSeconds(s),
  }));

  protected readonly busy = signal(false);
  protected readonly error = signal<FirewallErrorView | undefined>(undefined);
  /** Code the panel rejected; stays a field error until the code changes. */
  private readonly rejectedCode = signal<string | undefined>(undefined);

  protected readonly model = signal<ApplyModel>({
    rollback: String(
      this.settings.rollbackOptionsSeconds.includes(this.settings.defaultRollbackSeconds)
        ? this.settings.defaultRollbackSeconds
        : (this.settings.rollbackOptionsSeconds[0] ?? 0),
    ),
    confirmName: '',
    code: '',
  });

  /** Warnings exist: force, typed name and a fresh second factor are required. */
  protected readonly needsConfirmation =
    this.warnings.length > 0 || this.data.plan.requiresConfirmation;

  protected readonly applyForm = form(
    this.model,
    schema<ApplyModel>((p) => {
      if (!this.needsConfirmation) {
        return;
      }
      validate(p.confirmName, ({ value }) => {
        const v = value().trim();
        if (v === '') {
          return { kind: 'required', message: TEXTE.firewall.anwendenDialog.nameFehlt };
        }
        return v === this.data.serverName
          ? undefined
          : { kind: 'confirmName', message: TEXTE.firewall.anwendenDialog.nameFalsch };
      });
      validate(p.code, ({ value }) => {
        const v = value().trim();
        if (v === '') {
          return { kind: 'required', message: TEXTE.firewall.anwendenDialog.totpFehlt };
        }
        if (!this.codePattern.test(v)) {
          return { kind: 'pattern', message: TEXTE.firewall.anwendenDialog.totpFormat };
        }
        return this.rejectedCode() === value()
          ? { kind: 'totpRejected', message: TEXTE.firewall.anwendenDialog.totpFalsch }
          : undefined;
      });
    }),
  );

  protected readonly rollbackSeconds = computed(() => Number(this.model().rollback) || 0);

  protected apply(event: Event): void {
    event.preventDefault();
    void submit(this.applyForm, async () => {
      this.busy.set(true);
      this.error.set(undefined);
      this.rejectedCode.set(undefined);
      try {
        if (this.needsConfirmation && !(await this.verifyCode())) {
          return;
        }
        const res = await this.stepUp.run(() =>
          this.api.apply({
            serverId: this.data.serverId,
            source: this.data.source,
            rollbackAfterSeconds: this.rollbackSeconds(),
            force: this.needsConfirmation,
            confirmName: this.needsConfirmation ? this.model().confirmName.trim() : '',
            expectedCurrentHash: this.data.expectedCurrentHash,
          }),
        );
        this.ref.close(res);
      } catch (err) {
        this.error.set(firewallError(err));
      } finally {
        this.busy.set(false);
      }
    });
  }

  /** Verifies the typed TOTP code (fresh second factor); false keeps the dialog open. */
  private async verifyCode(): Promise<boolean> {
    const code = this.model().code;
    try {
      await this.session.verifyTotp(code.trim());
      return true;
    } catch (err) {
      if (isSessionExpired(err)) {
        this.ref.close();
        this.redirect.sessionExpired();
        return false;
      }
      const status = errorCode(err);
      if (status === Code.Unauthenticated || status === Code.InvalidArgument) {
        this.rejectedCode.set(code);
        this.applyForm.code().markAsTouched();
      } else {
        this.error.set({ kind: 'other', message: errorMessage(err), detail: '' });
      }
      return false;
    }
  }
}
