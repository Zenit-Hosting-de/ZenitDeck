import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { Code } from '@connectrpc/connect';
import { ZAlert, ZButton, ZDialogActions, ZDialogLayout } from 'zenit-ui';
import type { ProvPlan, ProvRun } from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { errorCode, errorMessage, isSessionExpired } from '../../core/api/errors';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { Session } from '../../core/auth/session';
import { StepUp } from '../../shared/step-up/step-up';
import { ConfirmFields, confirmErrors, confirmValid } from './confirm-fields';
import { K8S_PROVISIONING_SETTINGS } from './k8s-provisioning-settings';
import { PlanPreview } from './plan-preview';
import { provisioningError, type ProvisioningErrorView } from './provisioning-errors';
import { TEXTE } from '../../i18n/texte';

/** What {@link PlanConfirmDialog} shows and confirms. */
export interface PlanConfirmData {
  readonly title: string;
  readonly plan: ProvPlan;
  readonly clusterName: string;
  readonly serverNames: ReadonlyMap<string, string>;
  readonly confirmLabel: string;
  /** Sentence above the plan, e.g. what the change does not do. */
  readonly note?: string;
  /**
   * Confirms the plan. `confirmName` is the typed cluster name of a
   * destructive plan ('' otherwise).
   */
  readonly confirm: (confirmName: string) => Promise<ProvRun>;
}

/**
 * Shows a stored plan (steps per batch, warnings, destructive badge) and
 * confirms it. Destructive plans (remove nodes, restore) need the typed
 * cluster name and a fresh TOTP code, verified with AuthService.VerifyTotp
 * right before the confirm call (SECURITY.md 4.6); a panel answer "fresh
 * second factor required" opens the step-up prompt once. Closes with the
 * started {@link ProvRun}; errors stay in the dialog.
 */
@Component({
  selector: 'app-k8s-plan-confirm-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ConfirmFields, PlanPreview, ZAlert, ZButton, ZDialogActions, ZDialogLayout],
  template: `
    <z-dialog [title]="data.title">
      <form id="k8s-plan-confirm" class="z-stack" novalidate (submit)="submit($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="e.message" data-testid="confirm-error">{{
            e.detail
          }}</z-alert>
        }
        @if (data.note) {
          <p class="body-sm">{{ data.note }}</p>
        }
        <app-k8s-plan-preview
          [plan]="data.plan"
          [serverNames]="data.serverNames"
          [compact]="true"
        />
        @if (destructive) {
          <app-k8s-confirm-fields
            [clusterName]="data.clusterName"
            [errors]="errors()"
            [showErrors]="submitted()"
            [disabled]="busy()"
            [(name)]="name"
            [(code)]="code"
          />
        }
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ cancelLabel }}</button>
        <button
          [zBtn]="destructive ? 'danger' : 'primary'"
          type="submit"
          form="k8s-plan-confirm"
          data-testid="plan-confirm"
          [loading]="busy()"
        >
          {{ data.confirmLabel }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class PlanConfirmDialog {
  protected readonly ref = inject<DialogRef<ProvRun>>(DialogRef);
  protected readonly data = inject<PlanConfirmData>(DIALOG_DATA);
  private readonly session = inject(Session);
  private readonly redirect = inject(AuthRedirect);
  private readonly stepUp = inject(StepUp);
  private readonly codePattern = new RegExp(inject(K8S_PROVISIONING_SETTINGS).totpPattern);

  protected readonly cancelLabel = TEXTE.k8sProvisioning.knoten.abbrechen;
  protected readonly destructive = this.data.plan.destructive;
  protected readonly name = signal('');
  protected readonly code = signal('');
  protected readonly busy = signal(false);
  protected readonly submitted = signal(false);
  protected readonly error = signal<ProvisioningErrorView | undefined>(undefined);
  private readonly rejectedCode = signal('');

  protected readonly errors = computed(() =>
    confirmErrors(
      this.name(),
      this.code(),
      this.data.clusterName,
      this.codePattern,
      this.rejectedCode(),
    ),
  );

  protected async submit(event: Event): Promise<void> {
    event.preventDefault();
    if (this.busy()) {
      return;
    }
    this.submitted.set(true);
    if (this.destructive && !confirmValid(this.errors())) {
      return;
    }
    this.busy.set(true);
    this.error.set(undefined);
    try {
      if (this.destructive && !(await this.verifyCode())) {
        return;
      }
      const confirmName = this.destructive ? this.name().trim() : '';
      const run = await this.stepUp.run(() => this.data.confirm(confirmName));
      this.ref.close(run);
    } catch (err) {
      if (isSessionExpired(err)) {
        this.ref.close();
        this.redirect.sessionExpired();
        return;
      }
      this.error.set(provisioningError(err));
    } finally {
      this.busy.set(false);
    }
  }

  /** Verifies the typed TOTP code (fresh second factor); false keeps the dialog open. */
  private async verifyCode(): Promise<boolean> {
    const code = this.code().trim();
    try {
      await this.session.verifyTotp(code);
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
      } else {
        this.error.set({ kind: 'other', message: errorMessage(err), detail: '' });
      }
      return false;
    }
  }
}
