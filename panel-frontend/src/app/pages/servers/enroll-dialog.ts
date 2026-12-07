import { DialogRef } from '@angular/cdk/dialog';
import { Component, computed, inject, signal } from '@angular/core';
import { apply, form, FormField, maxLength, submit } from '@angular/forms/signals';
import {
  ZAlert,
  ZButton,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
  ZSelect,
  ZToast,
} from 'zenit-ui';
import type { CreateEnrollTokenResponse } from '../../../gen/zenitdeck/api/v1/server_pb';
import { errorMessage } from '../../core/api/errors';
import { ServerApi } from '../../core/api/server-api';
import { formatDateTime, formatRelative, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { TEXTE } from '../../i18n/texte';
import { PhCodeBlock } from '../../placeholders/code-block/code-block';
import { fieldError } from '../../shared/forms';
import { LabelEditor } from '../../shared/label-editor/label-editor';
import { labelRowsSchema } from '../../shared/label-editor/label-schema';
import { rowsToLabels, type LabelRow } from '../../shared/label-editor/labels';

/** Form model of the dialog. The lifetime is a string because it binds to a native select. */
export interface EnrollModel {
  name: string;
  labels: LabelRow[];
  ttlSeconds: string;
}

/**
 * "Add server" dialog: name (optional), labels and token lifetime; after
 * creation it shows the one-time install command with a copy action and the
 * expiry. Closes with `true` once a token was created.
 */
@Component({
  selector: 'app-enroll-dialog',
  imports: [
    FormField,
    LabelEditor,
    PhCodeBlock,
    ZAlert,
    ZButton,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZInput,
    ZSelect,
  ],
  templateUrl: './enroll-dialog.html',
  styleUrl: './enroll-dialog.scss',
})
export class EnrollDialog {
  private readonly ref = inject<DialogRef<boolean>>(DialogRef);
  private readonly api = inject(ServerApi);
  private readonly toast = inject(ZToast);
  private readonly settings = inject(APP_SETTINGS);

  protected readonly T = TEXTE.enroll;
  protected readonly fieldError = fieldError;

  protected readonly ttlOptions = this.settings.enrollTokenTtlOptionsSeconds.map((seconds) => ({
    value: String(seconds),
    label: TEXTE.enroll.ttl(seconds),
  }));

  protected readonly model = signal<EnrollModel>({
    name: '',
    labels: [],
    ttlSeconds: String(this.settings.enrollTokenDefaultTtlSeconds),
  });
  protected readonly enrollForm = form(this.model, (p) => {
    maxLength(p.name, this.settings.serverNameMaxLength, {
      message: TEXTE.labels.zuLang(this.settings.serverNameMaxLength),
    });
    apply(p.labels, labelRowsSchema(this.settings));
  });

  protected readonly busy = signal(false);
  protected readonly error = signal('');
  protected readonly token = signal<CreateEnrollTokenResponse | undefined>(undefined);

  /** "Gültig bis 07.12.2026, 15:55 (in 1 Stunde)." */
  protected readonly expiry = computed(() => {
    const expiresAt = toDate(this.token()?.expiresAt);
    if (!expiresAt) {
      return '';
    }
    const locale = this.settings.locale;
    return TEXTE.enroll.gueltigBis(
      formatDateTime(expiresAt, locale),
      formatRelative(expiresAt, new Date(), locale),
    );
  });

  /** Validates the form and requests the token. */
  protected create(event: Event): void {
    event.preventDefault();
    void submit(this.enrollForm, async () => {
      this.busy.set(true);
      this.error.set('');
      try {
        const { name, labels, ttlSeconds } = this.model();
        this.token.set(
          await this.api.createEnrollToken({
            name: name.trim(),
            labels: rowsToLabels(labels),
            ttlSeconds: Number(ttlSeconds),
          }),
        );
      } catch (err) {
        this.error.set(errorMessage(err));
      } finally {
        this.busy.set(false);
      }
    });
  }

  protected copied(): void {
    this.toast.success(TEXTE.enroll.kopiert);
  }

  protected copyFailed(): void {
    this.toast.error(TEXTE.enroll.kopierenFehler);
  }

  protected close(): void {
    this.ref.close(this.token() !== undefined);
  }
}
