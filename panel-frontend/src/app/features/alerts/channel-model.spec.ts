import { AlertSmtpSecurity } from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { DEFAULT_ALERTS_SETTINGS } from './alerts-settings';
import {
  channelTarget,
  channelToForm,
  emptyChannelForm,
  formToChannel,
  smtpPasswordRequired,
} from './channel-model';
import { testDiscordChannel, testSmtpChannel } from './testing';

const S = DEFAULT_ALERTS_SETTINGS.channels;

describe('channelToForm', () => {
  it('never carries secrets and keeps stored ones by default', () => {
    const form = channelToForm(testSmtpChannel(), S);
    expect(form).toMatchObject({
      kind: 'smtp',
      smtpHost: 'mail.example.org',
      smtpPort: '587',
      smtpSecurity: 'starttls',
      smtpPassword: '',
      hasPassword: true,
      replacePassword: false,
      smtpTo: 'ops@example.org',
    });
    expect(channelToForm(testDiscordChannel(), S)).toMatchObject({
      kind: 'discord',
      discordWebhook: '',
      hasWebhook: true,
      replaceWebhook: false,
    });
  });
});

describe('formToChannel', () => {
  it.each([
    ['kept password is sent empty', { replacePassword: false, smtpPassword: 'ignored' }, ''],
    ['replaced password is sent', { replacePassword: true, smtpPassword: 'n3u' }, 'n3u'],
    [
      'no username, no password',
      { smtpUsername: '', replacePassword: true, smtpPassword: 'x' },
      '',
    ],
  ])('%s', (_name, overrides, password) => {
    const model = { ...channelToForm(testSmtpChannel(), S), ...overrides };
    const channel = formToChannel(model, 'ch-mail');
    expect(channel.config).toMatchObject({ case: 'smtp', value: { password } });
  });

  it('builds a new SMTP channel', () => {
    const model = {
      ...emptyChannelForm(S),
      name: ' Mail ',
      smtpHost: ' mail.example.org ',
      smtpPort: '465',
      smtpSecurity: 'tls' as const,
      smtpFrom: 'z@example.org',
      smtpTo: 'a@example.org, b@example.org\na@example.org',
    };
    expect(formToChannel(model, '')).toEqual({
      id: '',
      name: 'Mail',
      enabled: true,
      config: {
        case: 'smtp',
        value: {
          host: 'mail.example.org',
          port: 465,
          security: AlertSmtpSecurity.TLS,
          username: '',
          password: '',
          from: 'z@example.org',
          to: ['a@example.org', 'b@example.org'],
        },
      },
    });
  });

  it.each([
    [
      'discord replaced',
      {
        kind: 'discord' as const,
        replaceWebhook: true,
        discordWebhook: ' https://discord.com/api/webhooks/1/x ',
      },
      { case: 'discord', value: { webhookUrl: 'https://discord.com/api/webhooks/1/x' } },
    ],
    [
      'discord kept',
      { kind: 'discord' as const, replaceWebhook: false, discordWebhook: 'x' },
      { case: 'discord', value: { webhookUrl: '' } },
    ],
    [
      'telegram kept',
      {
        kind: 'telegram' as const,
        replaceToken: false,
        telegramToken: 'x',
        telegramChatId: ' -100 ',
      },
      { case: 'telegram', value: { botToken: '', chatId: '-100' } },
    ],
  ])('%s', (_name, overrides, config) => {
    expect(formToChannel({ ...emptyChannelForm(S), ...overrides }, 'c').config).toEqual(config);
  });
});

describe('smtpPasswordRequired', () => {
  it.each([
    ['', true, false],
    ['user', true, true],
    ['user', false, false],
  ])('username %j replace %s -> %s', (smtpUsername, replacePassword, required) => {
    expect(smtpPasswordRequired({ ...emptyChannelForm(S), smtpUsername, replacePassword })).toBe(
      required,
    );
  });
});

describe('channelTarget', () => {
  it('describes the target without secrets', () => {
    expect(channelTarget(testSmtpChannel())).toBe('ops@example.org');
    expect(channelTarget(testDiscordChannel())).toBe('Webhook: Gesetzt');
  });
});
