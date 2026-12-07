import {
  AlertChannelKind,
  AlertSmtpSecurity,
  type AlertChannel,
} from '../../../gen/zenitdeck/api/v1/alerts_pb';
import type { ChannelInit } from './alerts-api';
import type { AlertChannelSettings } from './alerts-settings';
import { splitAddresses } from './validation';
import { TEXTE } from '../../i18n/texte';

export type ChannelKindKey = 'smtp' | 'discord' | 'telegram';
export const CHANNEL_KINDS: readonly ChannelKindKey[] = ['smtp', 'discord', 'telegram'];

export type SmtpSecurityKey = 'starttls' | 'tls';
export const SMTP_SECURITY_KEYS: readonly SmtpSecurityKey[] = ['starttls', 'tls'];

/** Kind of a channel as key; undefined for an unknown kind. */
export function channelKind(channel: AlertChannel): ChannelKindKey | undefined {
  if (channel.config.case) {
    return channel.config.case;
  }
  switch (channel.kind) {
    case AlertChannelKind.SMTP:
      return 'smtp';
    case AlertChannelKind.DISCORD:
      return 'discord';
    case AlertChannelKind.TELEGRAM:
      return 'telegram';
    default:
      return undefined;
  }
}

/**
 * Form model of the channel dialog. Secrets are write-only: the dialog never
 * receives them. `has*` tells whether the panel stores one; `replace*` is set
 * when the user wants to enter a new one (always for a secret that is not
 * stored yet).
 */
export interface ChannelFormModel {
  kind: ChannelKindKey;
  name: string;
  enabled: boolean;
  smtpHost: string;
  smtpPort: string;
  smtpSecurity: SmtpSecurityKey;
  smtpUsername: string;
  smtpPassword: string;
  smtpFrom: string;
  /** Recipients, separated by comma or line break. */
  smtpTo: string;
  discordWebhook: string;
  telegramToken: string;
  telegramChatId: string;
  hasPassword: boolean;
  hasWebhook: boolean;
  hasToken: boolean;
  replacePassword: boolean;
  replaceWebhook: boolean;
  replaceToken: boolean;
}

/** Model of a new channel. */
export function emptyChannelForm(settings: AlertChannelSettings): ChannelFormModel {
  return {
    kind: 'smtp',
    name: '',
    enabled: true,
    smtpHost: '',
    smtpPort: String(settings.smtpDefaultPort),
    smtpSecurity: 'starttls',
    smtpUsername: '',
    smtpPassword: '',
    smtpFrom: '',
    smtpTo: '',
    discordWebhook: '',
    telegramToken: '',
    telegramChatId: '',
    hasPassword: false,
    hasWebhook: false,
    hasToken: false,
    replacePassword: true,
    replaceWebhook: true,
    replaceToken: true,
  };
}

/** Model of an existing channel; secret inputs start empty and locked when stored. */
export function channelToForm(
  channel: AlertChannel,
  settings: AlertChannelSettings,
): ChannelFormModel {
  const model = emptyChannelForm(settings);
  model.name = channel.name;
  model.enabled = channel.enabled;
  model.kind = channelKind(channel) ?? 'smtp';
  const cfg = channel.config;
  switch (cfg.case) {
    case 'smtp':
      model.smtpHost = cfg.value.host;
      model.smtpPort = String(cfg.value.port || settings.smtpDefaultPort);
      model.smtpSecurity = cfg.value.security === AlertSmtpSecurity.TLS ? 'tls' : 'starttls';
      model.smtpUsername = cfg.value.username;
      model.smtpFrom = cfg.value.from;
      model.smtpTo = cfg.value.to.join(', ');
      model.hasPassword = cfg.value.hasPassword;
      model.replacePassword = !cfg.value.hasPassword;
      break;
    case 'discord':
      model.hasWebhook = cfg.value.hasWebhookUrl;
      model.replaceWebhook = !cfg.value.hasWebhookUrl;
      break;
    case 'telegram':
      model.telegramChatId = cfg.value.chatId;
      model.hasToken = cfg.value.hasBotToken;
      model.replaceToken = !cfg.value.hasBotToken;
      break;
  }
  return model;
}

/** True if the SMTP password input is required: a username is set and no password is stored or kept. */
export function smtpPasswordRequired(model: ChannelFormModel): boolean {
  return model.smtpUsername.trim() !== '' && model.replacePassword;
}

type ConfigInit = Exclude<ChannelInit, AlertChannel>['config'];

function configOf(model: ChannelFormModel): ConfigInit {
  switch (model.kind) {
    case 'discord':
      return {
        case: 'discord',
        value: { webhookUrl: model.replaceWebhook ? model.discordWebhook.trim() : '' },
      };
    case 'telegram':
      return {
        case: 'telegram',
        value: {
          botToken: model.replaceToken ? model.telegramToken.trim() : '',
          chatId: model.telegramChatId.trim(),
        },
      };
    default: {
      const username = model.smtpUsername.trim();
      return {
        case: 'smtp',
        value: {
          host: model.smtpHost.trim(),
          port: Number(model.smtpPort.trim()),
          security:
            model.smtpSecurity === 'tls' ? AlertSmtpSecurity.TLS : AlertSmtpSecurity.STARTTLS,
          username,
          // An empty password keeps the stored one (proto contract); without a
          // username none is needed.
          password: username !== '' && model.replacePassword ? model.smtpPassword : '',
          from: model.smtpFrom.trim(),
          to: [...new Set(splitAddresses(model.smtpTo))],
        },
      };
    }
  }
}

/**
 * Builds the channel message from a validated form model. Secrets that are
 * kept are sent empty, which the panel reads as "unchanged".
 */
export function formToChannel(model: ChannelFormModel, id: string): ChannelInit {
  return { id, name: model.name.trim(), enabled: model.enabled, config: configOf(model) };
}

/** Short description of where a channel delivers, without secrets. */
export function channelTarget(channel: AlertChannel): string {
  const cfg = channel.config;
  const G = TEXTE.alarme.kanalDialog.geheimnis;
  switch (cfg.case) {
    case 'smtp':
      return cfg.value.to.length <= 2
        ? cfg.value.to.join(', ')
        : TEXTE.alarme.kanaele.empfaenger(cfg.value.to.length);
    case 'discord':
      return `Webhook: ${cfg.value.hasWebhookUrl ? G.gesetzt : G.nichtGesetzt}`;
    case 'telegram':
      return `Chat ${cfg.value.chatId}`;
    default:
      return TEXTE.alarme.liste.unbekannt;
  }
}
