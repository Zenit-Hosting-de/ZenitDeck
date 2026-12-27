import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, inject, signal } from '@angular/core';
import {
  FormField,
  form,
  maxLength,
  schema,
  submit,
  validate,
  type Schema,
} from '@angular/forms/signals';
import {
  ZAlert,
  ZBadge,
  ZButton,
  ZCheckbox,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
  ZSelect,
} from 'zenit-ui';
import type { AlertChannel } from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { fieldError } from '../../shared/forms';
import { AlertsApi } from './alerts-api';
import { alertsError } from './alerts-errors';
import { ALERTS_SETTINGS, type AlertChannelSettings } from './alerts-settings';
import {
  CHANNEL_KINDS,
  SMTP_SECURITY_KEYS,
  channelToForm,
  emptyChannelForm,
  formToChannel,
  smtpPasswordRequired,
  type ChannelFormModel,
} from './channel-model';
import {
  firstInvalidAddress,
  isDiscordWebhook,
  isEmail,
  isHost,
  isPort,
  isTelegramChat,
  isTelegramToken,
  splitAddresses,
} from './validation';
import { TEXTE } from '../../i18n/texte';

/** Data of {@link ChannelDialog}. */
export interface ChannelDialogData {
  /** Channel to edit; absent for a new channel. */
  readonly channel?: AlertChannel;
}

const K = TEXTE.alarme.kanalDialog;

type Secret = 'password' | 'webhook' | 'token';

/**
 * Validation of the channel form. Only the fields of the chosen kind are
 * checked; a stored secret that is kept needs no input.
 */
export function channelFormSchema(settings: AlertChannelSettings): Schema<ChannelFormModel> {
  return schema<ChannelFormModel>((p) => {
    validate(p.name, ({ value }) =>
      value().trim() === '' ? { kind: 'required', message: K.nameFehlt } : undefined,
    );
    maxLength(p.name, settings.nameMaxLength, { message: K.nameZuLang(settings.nameMaxLength) });

    // SMTP
    validate(p.smtpHost, ({ value, valueOf }) =>
      valueOf(p.kind) === 'smtp' && !isHost(value().trim(), settings.hostMaxLength)
        ? { kind: 'host', message: K.smtp.hostUngueltig }
        : undefined,
    );
    validate(p.smtpPort, ({ value, valueOf }) =>
      valueOf(p.kind) === 'smtp' && !isPort(value())
        ? { kind: 'port', message: K.smtp.portUngueltig }
        : undefined,
    );
    validate(p.smtpUsername, ({ value, valueOf }) =>
      valueOf(p.kind) === 'smtp' && value().length > settings.addressMaxLength
        ? { kind: 'maxLength', message: K.geheimnis.zuLang(settings.addressMaxLength) }
        : undefined,
    );
    validate(p.smtpPassword, ({ value, valueOf }) => {
      if (valueOf(p.kind) !== 'smtp') {
        return undefined;
      }
      const model = {
        smtpUsername: valueOf(p.smtpUsername),
        replacePassword: valueOf(p.replacePassword),
      } as ChannelFormModel;
      return secretError(value(), smtpPasswordRequired(model), settings);
    });
    validate(p.smtpFrom, ({ value, valueOf }) => {
      if (valueOf(p.kind) !== 'smtp') {
        return undefined;
      }
      const from = value().trim();
      if (from === '') {
        return { kind: 'required', message: K.smtp.adresseFehlt };
      }
      return isEmail(from, settings.addressMaxLength)
        ? undefined
        : { kind: 'email', message: K.smtp.adresseUngueltig(from) };
    });
    validate(p.smtpTo, ({ value, valueOf }) => {
      if (valueOf(p.kind) !== 'smtp') {
        return undefined;
      }
      const addresses = splitAddresses(value());
      if (addresses.length === 0) {
        return { kind: 'required', message: K.smtp.adresseFehlt };
      }
      if (new Set(addresses).size > settings.smtpMaxRecipients) {
        return { kind: 'tooMany', message: K.smtp.zuVieleEmpfaenger(settings.smtpMaxRecipients) };
      }
      const bad = firstInvalidAddress(value(), settings.addressMaxLength);
      return bad ? { kind: 'email', message: K.smtp.adresseUngueltig(bad) } : undefined;
    });

    // Discord
    validate(p.discordWebhook, ({ value, valueOf }) => {
      if (valueOf(p.kind) !== 'discord' || !valueOf(p.replaceWebhook)) {
        return undefined;
      }
      const url = value().trim();
      return (
        secretError(url, true, settings) ??
        (isDiscordWebhook(url)
          ? undefined
          : { kind: 'webhook', message: K.discord.webhookUngueltig })
      );
    });

    // Telegram
    validate(p.telegramToken, ({ value, valueOf }) => {
      if (valueOf(p.kind) !== 'telegram' || !valueOf(p.replaceToken)) {
        return undefined;
      }
      const token = value().trim();
      return (
        secretError(token, true, settings) ??
        (isTelegramToken(token) ? undefined : { kind: 'token', message: K.telegram.tokenUngueltig })
      );
    });
    validate(p.telegramChatId, ({ value, valueOf }) =>
      valueOf(p.kind) === 'telegram' && !isTelegramChat(value().trim())
        ? { kind: 'chat', message: K.telegram.chatIdUngueltig }
        : undefined,
    );
  });
}

function secretError(value: string, needed: boolean, settings: AlertChannelSettings) {
  if (needed && value === '') {
    return { kind: 'required', message: K.geheimnis.fehlt };
  }
  if (value.length > settings.secretMaxLength) {
    return { kind: 'maxLength', message: K.geheimnis.zuLang(settings.secretMaxLength) };
  }
  return undefined;
}

/**
 * Create or edit a notification channel (SMTP, Discord webhook, Telegram
 * bot). Secrets are write-only: a stored one shows as "Gesetzt" and is kept
 * unless the user chooses "Ersetzen". Saves itself and closes with the
 * stored channel.
 */
@Component({
  selector: 'app-channel-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    ZAlert,
    ZBadge,
    ZButton,
    ZCheckbox,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZInput,
    ZSelect,
  ],
  templateUrl: './channel-dialog.html',
})
export class ChannelDialog {
  protected readonly ref = inject<DialogRef<AlertChannel>>(DialogRef);
  private readonly data = inject<ChannelDialogData>(DIALOG_DATA);
  private readonly api = inject(AlertsApi);
  private readonly settings = inject(ALERTS_SETTINGS).channels;

  protected readonly T = K;
  protected readonly arten = TEXTE.alarme.kanaele.arten;
  protected readonly fieldError = fieldError;
  protected readonly kinds = CHANNEL_KINDS;
  protected readonly securities = SMTP_SECURITY_KEYS;
  protected readonly editing = this.data.channel !== undefined;
  protected readonly title = this.data.channel
    ? K.titelBearbeiten(this.data.channel.name)
    : K.titelNeu;

  protected readonly model = signal<ChannelFormModel>(
    this.data.channel
      ? channelToForm(this.data.channel, this.settings)
      : emptyChannelForm(this.settings),
  );
  protected readonly channelForm = form(this.model, channelFormSchema(this.settings));

  protected readonly busy = signal(false);
  protected readonly error = signal<ReturnType<typeof alertsError> | undefined>(undefined);

  /** Switches a stored secret between "keep" and "replace"; keeping clears the input. */
  protected replaceSecret(secret: Secret, replace: boolean): void {
    const f = this.channelForm;
    switch (secret) {
      case 'password':
        f.replacePassword().value.set(replace);
        f.smtpPassword().value.set('');
        break;
      case 'webhook':
        f.replaceWebhook().value.set(replace);
        f.discordWebhook().value.set('');
        break;
      case 'token':
        f.replaceToken().value.set(replace);
        f.telegramToken().value.set('');
        break;
    }
  }

  protected save(event: Event): void {
    event.preventDefault();
    void submit(this.channelForm, async () => {
      this.busy.set(true);
      this.error.set(undefined);
      try {
        const channel = formToChannel(this.model(), this.data.channel?.id ?? '');
        const saved = this.editing
          ? await this.api.updateChannel(channel)
          : await this.api.createChannel(channel);
        if (saved) {
          this.ref.close(saved);
        } else {
          this.error.set({ message: K.fehler, detail: '' });
        }
      } catch (err) {
        this.error.set(alertsError(err));
      } finally {
        this.busy.set(false);
      }
    });
  }
}
