import { DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { FormField, form, submit, validate } from '@angular/forms/signals';
import {
  ZAlert,
  ZButton,
  ZCheckbox,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
  ZSelect,
  ZToast,
} from 'zenit-ui';
import type { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import type { CreateAPITokenResponse } from '../../../gen/zenitdeck/api/v1/tokens_pb';
import { Session } from '../../core/auth/session';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { TEXTE } from '../../i18n/texte';
import { PhCodeBlock } from '../../placeholders/code-block/code-block';
import { fieldError } from '../../shared/forms';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { apiErrorText } from '../rollouts/api-errors';
import { ApiTokensApi, type CreateTokenParams } from './api-tokens-api';
import { API_TOKENS_SETTINGS } from './api-tokens-settings';
import { roleOptions, tokenNameError, ttlOptions } from './token-model';

/** Form model; role and lifetimes are strings because they bind to native selects. */
export interface CreateTokenModel {
  name: string;
  role: string;
  ttlHours: string;
  dangerousTtlHours: string;
  dangerous: boolean;
}

/** Converts the form model into the request parameters at `now`. */
export function toCreateTokenParams(model: CreateTokenModel, now: Date): CreateTokenParams {
  const hours = Number(model.dangerous ? model.dangerousTtlHours : model.ttlHours);
  return {
    name: model.name.trim(),
    role: Number(model.role) as Role,
    expiresAt: new Date(now.getTime() + hours * 3_600_000),
    dangerous: model.dangerous,
  };
}

/**
 * Dialog "API-Token anlegen": name, role (at most the user's own), lifetime
 * and the "dangerous" flag (SECURITY.md 4.5: only such tokens pass checks
 * for a fresh second factor; creating a dangerous token or an admin token —
 * including an unspecified role for an admin user — needs a fresh TOTP, which
 * {@link StepUp} asks for). After creation it shows the secret once with a
 * copy action. Closes with `true` once a token was created.
 */
@Component({
  selector: 'app-create-token-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    PhCodeBlock,
    ZAlert,
    ZButton,
    ZCheckbox,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZInput,
    ZSelect,
  ],
  template: `
    <z-dialog [title]="result() ? D.ergebnisTitel(result()?.token?.name ?? '') : D.titel">
      @if (result(); as res) {
        <div class="z-stack" data-testid="token-secret">
          <z-alert status="warning" icon="key" [title]="D.einmaligTitel">{{
            D.einmaligText
          }}</z-alert>
          @if (expiry()) {
            <p class="body-sm">{{ expiry() }}</p>
          }
          <app-ph-code-block
            [code]="res.secret"
            [label]="D.geheimnis"
            [hint]="D.geheimnisHinweis"
            [copyLabel]="D.kopieren"
            [rows]="1"
            (copied)="copied()"
            (copyFailed)="copyFailed()"
          />
        </div>
      } @else {
        <form id="api-token-form" class="z-stack" novalidate (submit)="create($event)">
          @if (error()) {
            <z-alert status="danger" icon="error" [title]="D.fehler">{{ error() }}</z-alert>
          }
          <z-field
            [label]="D.name"
            for="api-token-name"
            [hint]="D.nameHinweis"
            [error]="fieldError(tokenForm.name())"
          >
            <input zInput id="api-token-name" autocomplete="off" [formField]="tokenForm.name" />
          </z-field>
          <z-field [label]="D.rolle" for="api-token-role" [hint]="D.rolleHinweis">
            <z-select>
              <select id="api-token-role" [formField]="tokenForm.role">
                @for (option of roles(); track option.value) {
                  <option [value]="option.value">{{ option.label }}</option>
                }
              </select>
            </z-select>
          </z-field>
          <z-checkbox [formField]="tokenForm.dangerous" data-testid="api-token-dangerous">{{
            D.gefaehrlich
          }}</z-checkbox>
          @if (model().dangerous) {
            <z-alert status="warning" icon="warning">{{ dangerousHint }}</z-alert>
            <z-field [label]="D.gueltigkeit" for="api-token-ttl" [hint]="D.gueltigkeitHinweis">
              <z-select>
                <select id="api-token-ttl" [formField]="tokenForm.dangerousTtlHours">
                  @for (option of dangerousTtls; track option.value) {
                    <option [value]="option.value">{{ option.label }}</option>
                  }
                </select>
              </z-select>
            </z-field>
          } @else {
            <z-field [label]="D.gueltigkeit" for="api-token-ttl" [hint]="D.gueltigkeitHinweis">
              <z-select>
                <select id="api-token-ttl" [formField]="tokenForm.ttlHours">
                  @for (option of ttls; track option.value) {
                    <option [value]="option.value">{{ option.label }}</option>
                  }
                </select>
              </z-select>
            </z-field>
          }
        </form>
      }

      @if (result()) {
        <ng-container zDialogActions>
          <button zBtn="primary" type="button" (click)="close()">{{ D.fertig }}</button>
        </ng-container>
      } @else {
        <ng-container zDialogActions>
          <button zBtn="ghost" type="button" (click)="close()">{{ D.abbrechen }}</button>
          <button zBtn="primary" type="submit" form="api-token-form" [loading]="busy()">
            {{ D.erzeugen }}
          </button>
        </ng-container>
      }
    </z-dialog>
  `,
})
export class CreateTokenDialog {
  private readonly ref = inject<DialogRef<boolean>>(DialogRef);
  private readonly api = inject(ApiTokensApi);
  private readonly stepUp = inject(StepUp);
  private readonly toast = inject(ZToast);
  private readonly session = inject(Session);
  private readonly settings = inject(API_TOKENS_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly D = TEXTE.apiTokens.dialog;
  protected readonly fieldError = fieldError;
  protected readonly roles = computed(() => roleOptions(this.session.user()?.role));
  protected readonly ttls = ttlOptions(false, this.settings);
  protected readonly dangerousTtls = ttlOptions(true, this.settings);
  protected readonly dangerousHint = this.D.gefaehrlichHinweis(
    TEXTE.apiTokens.dauer(Math.max(...this.settings.dangerousTtlHours)),
  );

  protected readonly model = signal<CreateTokenModel>({
    name: '',
    role: String(this.session.user()?.role ?? ''),
    ttlHours: String(this.settings.defaultTtlHours),
    dangerousTtlHours: String(this.settings.defaultDangerousTtlHours),
    dangerous: false,
  });
  protected readonly tokenForm = form(this.model, (p) => {
    validate(p.name, ({ value }) => {
      const message = tokenNameError(value(), this.settings);
      return message ? { kind: 'name', message } : undefined;
    });
  });

  protected readonly busy = signal(false);
  protected readonly error = signal('');
  protected readonly result = signal<CreateAPITokenResponse | undefined>(undefined);
  protected readonly expiry = computed(() => {
    const at = toDate(this.result()?.token?.expiresAt);
    return at ? this.D.ablauf(formatDateTime(at, this.locale)) : '';
  });

  protected create(event: Event): void {
    event.preventDefault();
    void submit(this.tokenForm, async () => {
      this.busy.set(true);
      this.error.set('');
      try {
        const params = toCreateTokenParams(this.model(), new Date());
        // Dangerous and admin tokens (including unspecified role for admins) need a fresh second factor (SECURITY.md 4.5).
        this.result.set(await this.stepUp.run(() => this.api.create(params)));
      } catch (err) {
        if (!(err instanceof StepUpCanceledError)) {
          this.error.set(apiErrorText(err));
        }
      } finally {
        this.busy.set(false);
      }
    });
  }

  protected copied(): void {
    this.toast.success(this.D.kopiert);
  }

  protected copyFailed(): void {
    this.toast.error(this.D.kopierenFehler);
  }

  protected close(): void {
    this.ref.close(this.result() !== undefined);
  }
}
