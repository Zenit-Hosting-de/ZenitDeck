import {
  afterNextRender,
  ChangeDetectionStrategy,
  Component,
  type ElementRef,
  inject,
  Injector,
  input,
  signal,
  viewChild,
} from '@angular/core';
import { form, FormField, pattern, required, submit, validate } from '@angular/forms/signals';
import { Router } from '@angular/router';
import { Code } from '@connectrpc/connect';
import { ZAlert, ZButton, ZField, ZInput, ZPageHeader, ZPanel } from 'zenit-ui';
import { errorCode, errorMessage, isSessionExpired } from '../../core/api/errors';
import { REASON_EXPIRED } from '../../core/auth/auth-redirect';
import { safeRedirect } from '../../core/auth/redirect';
import { Session } from '../../core/auth/session';
import { TEXTE } from '../../i18n/texte';
import { fieldError } from '../../shared/forms';

/** Steps of the login. */
export type LoginStep = 'credentials' | 'totp';

/**
 * Login page: username and password first, then the mandatory TOTP code.
 * After success the user returns to `?redirect=` (validated) or the server list.
 */
@Component({
  selector: 'app-login',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormField, ZAlert, ZButton, ZField, ZInput, ZPageHeader, ZPanel],
  templateUrl: './login.html',
  styleUrl: './login.scss',
})
export class Login {
  private readonly session = inject(Session);
  private readonly router = inject(Router);
  private readonly injector = inject(Injector);

  private readonly usernameInput = viewChild<ElementRef<HTMLInputElement>>('usernameInput');
  private readonly passwordInput = viewChild<ElementRef<HTMLInputElement>>('passwordInput');
  private readonly totpInput = viewChild<ElementRef<HTMLInputElement>>('totpInput');

  /** Address to return to after login, from the query string. */
  readonly redirect = input<string | undefined>(undefined);
  /** Why the user was sent here, from the query string (`abgelaufen`). */
  readonly grund = input<string | undefined>(undefined);

  protected readonly T = TEXTE.login;
  protected readonly APP = TEXTE.app;
  protected readonly REASON_EXPIRED = REASON_EXPIRED;
  protected readonly fieldError = fieldError;

  protected readonly step = signal<LoginStep>('credentials');
  protected readonly busy = signal(false);
  protected readonly error = signal('');

  protected readonly credentials = signal({ username: '', password: '' });
  protected readonly credentialsForm = form(this.credentials, (p) => {
    required(p.username, { message: this.T.benutzernameFehlt });
    validate(p.username, ({ value }) =>
      value() !== '' && value().trim() === ''
        ? { kind: 'required', message: this.T.benutzernameFehlt }
        : undefined,
    );
    required(p.password, { message: this.T.passwortFehlt });
  });

  protected readonly totp = signal({ code: '' });
  protected readonly totpForm = form(this.totp, (p) => {
    required(p.code, { message: this.T.totpFehlt });
    pattern(p.code, /^\d{6}$/, { message: this.T.totpFormat });
  });

  /** Sends username and password. */
  protected submitCredentials(event: Event): void {
    event.preventDefault();
    void submit(this.credentialsForm, {
      action: async () => {
        await this.run(async () => {
          const { username, password } = this.credentials();
          const res = await this.session.login(username.trim(), password);
          if (res.mfaRequired) {
            this.step.set('totp');
            this.focusAfterRender(() => this.totpInput());
            return;
          }
          // The panel always demands TOTP; without the step the session must already be complete.
          if (await this.session.check()) {
            await this.finish();
          } else {
            this.error.set(this.T.keinZweiterFaktor);
          }
        }, this.T.falscheDaten);
      },
      onInvalid: () => {
        this.focusAfterRender(() =>
          this.credentialsForm.username().invalid() ? this.usernameInput() : this.passwordInput(),
        );
      },
    });
  }

  /** Sends the TOTP code and completes the login. */
  protected submitTotp(event: Event): void {
    event.preventDefault();
    void submit(this.totpForm, {
      action: async () => {
        await this.run(
          async () => {
            await this.session.verifyTotp(this.totp().code);
            await this.finish();
          },
          this.T.falscherCode,
          (err) => {
            if (isSessionExpired(err)) {
              this.back();
              return this.APP.sitzungAbgelaufen;
            }
            return undefined;
          },
        );
      },
      onInvalid: () => {
        this.focusAfterRender(() => this.totpInput());
      },
    });
  }

  /** Returns to the first step and forgets the entered password. */
  protected back(): void {
    this.step.set('credentials');
    this.error.set('');
    this.credentialsForm.password().reset('');
    this.totpForm().reset({ code: '' });
    this.focusAfterRender(() => this.usernameInput());
  }

  private focusAfterRender(target: () => ElementRef<HTMLInputElement> | undefined): void {
    afterNextRender(() => target()?.nativeElement.focus(), { injector: this.injector });
  }

  private async run(
    action: () => Promise<void>,
    rejectedText: string,
    onError?: (err: unknown) => string | undefined,
  ): Promise<void> {
    this.busy.set(true);
    this.error.set('');
    try {
      await action();
    } catch (err) {
      this.error.set(onError?.(err) ?? loginErrorText(err, rejectedText));
    } finally {
      this.busy.set(false);
    }
  }

  private async finish(): Promise<void> {
    await this.router.navigateByUrl(safeRedirect(this.redirect()));
  }
}

/** Maps a login error to its sentence; `rejectedText` stands for wrong credentials or code. */
export function loginErrorText(err: unknown, rejectedText: string): string {
  if (isSessionExpired(err)) {
    return TEXTE.app.sitzungAbgelaufen;
  }
  switch (errorCode(err)) {
    case Code.Unauthenticated:
    case Code.InvalidArgument:
      return rejectedText;
    case Code.ResourceExhausted:
      return TEXTE.login.zuVieleVersuche;
    default:
      return errorMessage(err);
  }
}
