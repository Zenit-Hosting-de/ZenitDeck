import { DialogRef } from '@angular/cdk/dialog';
import {
  afterNextRender,
  ChangeDetectionStrategy,
  Component,
  type ElementRef,
  inject,
  Injector,
  signal,
  viewChild,
} from '@angular/core';
import { FormField, form, pattern, required, submit, validate } from '@angular/forms/signals';
import { Code } from '@connectrpc/connect';
import { ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput } from 'zenit-ui';
import { errorCode, errorMessage, isSessionExpired } from '../../core/api/errors';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { Session } from '../../core/auth/session';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { TEXTE } from '../../i18n/texte';
import { fieldError } from '../forms';

/** Form model of the step-up dialog. */
export interface StepUpModel {
  code: string;
}

/**
 * Asks for the current TOTP code and verifies it on the existing session
 * (AuthService.VerifyTotp refreshes the time of the last second factor,
 * SECURITY 4.5/4.6). Closes with `true` once verified; Escape, the backdrop
 * and "Abbrechen" close it without a result. A rejected code is shown at the
 * field and keeps the dialog open; an expired session closes the dialog and
 * redirects to login; other failures appear as an alert.
 */
@Component({
  selector: 'app-step-up-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormField, ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput],
  template: `
    <z-dialog [title]="T.titel">
      <form id="step-up-form" class="z-stack" novalidate (submit)="verify($event)">
        <p class="body-sm">{{ T.text }}</p>
        @if (error()) {
          <z-alert status="danger" icon="error" role="alert">{{ error() }}</z-alert>
        }
        <z-field [label]="T.feld" for="step-up-code" [hint]="T.hinweis" [error]="codeError()">
          <input
            #codeInput
            zInput
            mono
            id="step-up-code"
            type="text"
            inputmode="numeric"
            autocomplete="one-time-code"
            autocapitalize="none"
            autocorrect="off"
            spellcheck="false"
            [formField]="codeForm.code"
          />
        </z-field>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="cancel()">{{ T.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="step-up-form" [loading]="busy()">
          {{ T.bestaetigen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class StepUpDialog {
  private readonly ref = inject<DialogRef<boolean>>(DialogRef);
  private readonly session = inject(Session);
  private readonly redirect = inject(AuthRedirect);
  private readonly injector = inject(Injector);
  private readonly codePattern = new RegExp(inject(APP_SETTINGS).totpPattern);
  private readonly codeInput = viewChild<ElementRef<HTMLInputElement>>('codeInput');

  protected readonly T = TEXTE.stepUp;
  protected readonly busy = signal(false);
  /** Failure that is not about the code itself (panel unreachable, rate limit). */
  protected readonly error = signal('');
  /** Code the panel rejected; it stays a field error until the code changes. */
  private readonly rejectedCode = signal<string | undefined>(undefined);

  protected readonly model = signal<StepUpModel>({ code: '' });
  protected readonly codeForm = form(this.model, (p) => {
    required(p.code, { message: TEXTE.stepUp.fehlt });
    pattern(p.code, this.codePattern, { message: TEXTE.stepUp.format });
    validate(p.code, ({ value }) =>
      this.rejectedCode() === value() ? { kind: 'totpRejected', message: TEXTE.stepUp.falsch } : undefined,
    );
  });

  protected codeError(): string {
    return fieldError(this.codeForm.code());
  }

  protected cancel(): void {
    this.ref.close(false);
  }

  protected verify(event: Event): void {
    event.preventDefault();
    void submit(this.codeForm, {
      action: async () => {
        const code = this.model().code.trim();
        this.busy.set(true);
        this.error.set('');
        this.rejectedCode.set(undefined);
        try {
          await this.session.verifyTotp(code);
          this.ref.close(true);
        } catch (err) {
          if (isSessionExpired(err)) {
            this.ref.close(false);
            this.redirect.sessionExpired();
            return;
          }
          const status = errorCode(err);
          if (status === Code.Unauthenticated || status === Code.InvalidArgument) {
            this.rejectedCode.set(this.model().code);
            this.focusCode();
          } else {
            this.error.set(errorMessage(err));
          }
        } finally {
          this.busy.set(false);
        }
      },
      onInvalid: () => this.focusCode(),
    });
  }

  private focusCode(): void {
    afterNextRender(() => this.codeInput()?.nativeElement.focus(), { injector: this.injector });
  }
}
