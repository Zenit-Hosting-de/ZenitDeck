import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  AlertChannelSchema,
  AlertService,
  type AlertChannel,
} from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { TEXTE } from '../../i18n/texte';
import { ChannelDialog, type ChannelDialogData } from './channel-dialog';
import { clickButton, settle, type } from './spec-helpers';
import { testDiscordChannel, testSmtpChannel } from './testing';

async function setup(
  data: ChannelDialogData,
  opts: { error?: Error; returnUndefined?: boolean } = {},
) {
  const requests: { op: string; channel: AlertChannel | undefined }[] = [];
  const ref = { close: vi.fn() };
  let nextError = opts.error;
  const transport = createRouterTransport((router) =>
    router.service(AlertService, {
      createChannel: (req) => {
        requests.push({ op: 'create', channel: req.channel });
        if (nextError) {
          const err = nextError;
          nextError = undefined;
          throw err;
        }
        return {
          channel: opts.returnUndefined
            ? undefined
            : req.channel
              ? Object.assign(req.channel, { id: 'new' })
              : undefined,
        };
      },
      updateChannel: (req) => {
        requests.push({ op: 'update', channel: req.channel });
        if (nextError) {
          const err = nextError;
          nextError = undefined;
          throw err;
        }
        return { channel: opts.returnUndefined ? undefined : req.channel };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: data },
    ],
  });
  const fixture = TestBed.createComponent(ChannelDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const submit = async () => {
    el.querySelector('form')?.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
  };
  return { fixture, el, ref, requests, submit };
}

const errors = (el: HTMLElement) =>
  [...el.querySelectorAll('.z-field__error')].map((e) => e.textContent?.trim());

describe('ChannelDialog', () => {
  it('shows a stored password as "Gesetzt" and keeps it on save', async () => {
    const { el, requests, submit } = await setup({ channel: testSmtpChannel() });
    expect(el.querySelector('#channel-smtp-password')).toBeNull();
    expect(el.querySelector('[data-testid="secret-password"]')?.textContent).toContain('Gesetzt');
    // The kind cannot change on edit.
    expect(el.querySelector('#channel-kind')).toBeNull();
    await submit();
    expect(requests[0]?.op).toBe('update');
    expect(requests[0]?.channel?.config).toMatchObject({
      case: 'smtp',
      value: { password: '', host: 'mail.example.org' },
    });
  });

  it('requires a new password after "Ersetzen" and sends it', async () => {
    const { el, fixture, requests, submit } = await setup({ channel: testSmtpChannel() });
    clickButton(el, 'Ersetzen');
    await settle(fixture);
    expect(el.querySelector('#channel-smtp-password')).not.toBeNull();
    await submit();
    expect(requests).toEqual([]);
    expect(errors(el)).toContain('Dieser Wert wird benötigt.');

    type(el, '#channel-smtp-password', 'n3u-geheim');
    await submit();
    expect(requests[0]?.channel?.config).toMatchObject({
      case: 'smtp',
      value: { password: 'n3u-geheim' },
    });
  });

  it('"Beibehalten" goes back to the stored secret', async () => {
    const { el, fixture } = await setup({ channel: testDiscordChannel() });
    clickButton(el, 'Ersetzen');
    await settle(fixture);
    type(el, '#channel-discord-webhook', 'https://discord.com/api/webhooks/1/abc');
    clickButton(el, 'Beibehalten');
    await settle(fixture);
    expect(el.querySelector('#channel-discord-webhook')).toBeNull();
    expect(el.querySelector('[data-testid="secret-webhook"]')).not.toBeNull();
  });

  it('validates and creates a new Discord webhook channel', async () => {
    const { el, fixture, ref, requests, submit } = await setup({});
    type(el, '#channel-kind', 'discord');
    await settle(fixture);
    type(el, '#channel-name', 'Discord Ops');
    type(el, '#channel-discord-webhook', 'https://evil.example/api/webhooks/1/abc');
    await submit();
    expect(requests).toEqual([]);
    expect(errors(el)).toContain(TEXTE.alarme.kanalDialog.discord.webhookUngueltig);

    type(el, '#channel-discord-webhook', 'https://discord.com/api/webhooks/12345/abcDEF');
    await submit();
    expect(requests[0]).toMatchObject({
      op: 'create',
      channel: {
        name: 'Discord Ops',
        config: {
          case: 'discord',
          value: { webhookUrl: 'https://discord.com/api/webhooks/12345/abcDEF' },
        },
      },
    });
    expect(ref.close).toHaveBeenCalledTimes(1);
  });

  it('keeps, replaces, and reverts a stored Telegram bot token', async () => {
    const tg = create(AlertChannelSchema, {
      id: 'ch-tg',
      name: 'TG Ops',
      enabled: true,
      config: { case: 'telegram', value: { chatId: '-100123456', hasBotToken: true } },
    });
    const { el, fixture, requests, submit } = await setup({ channel: tg });
    expect(el.querySelector('[data-testid="secret-token"]')).not.toBeNull();

    clickButton(el, 'Ersetzen');
    await settle(fixture);
    type(el, '#channel-telegram-token', '123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw');
    clickButton(el, 'Beibehalten');
    await settle(fixture);
    expect(el.querySelector('#channel-telegram-token')).toBeNull();

    await submit();
    expect(requests[0]?.channel?.config).toMatchObject({
      case: 'telegram',
      value: { botToken: '', chatId: '-100123456' },
    });
  });

  it('validates a new Telegram channel', async () => {
    const { el, fixture, requests, submit } = await setup({});
    type(el, '#channel-kind', 'telegram');
    await settle(fixture);
    type(el, '#channel-name', 'Bereitschaft');
    type(el, '#channel-telegram-token', 'kaputt');
    type(el, '#channel-telegram-chat', 'kein-chat');
    await submit();
    expect(requests).toEqual([]);
    expect(errors(el)).toEqual(
      expect.arrayContaining([
        'Das Token hat die Form 123456:ABC… .',
        'Gib eine numerische Chat-ID oder einen @kanalnamen an.',
      ]),
    );

    type(el, '#channel-telegram-token', '123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw');
    type(el, '#channel-telegram-chat', '-1001234567890');
    await submit();
    expect(requests[0]).toMatchObject({
      op: 'create',
      channel: {
        name: 'Bereitschaft',
        config: {
          case: 'telegram',
          value: {
            botToken: '123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw',
            chatId: '-1001234567890',
          },
        },
      },
    });
  });

  it('validates SMTP host, port, addresses, recipient cap, and optional auth', async () => {
    const { el, requests, submit } = await setup({});
    type(el, '#channel-name', 'Mail');
    type(el, '#channel-smtp-host', 'mail example');
    type(el, '#channel-smtp-port', '70000');
    type(el, '#channel-smtp-from', 'nope');
    type(el, '#channel-smtp-to', 'ops@example.org, kaputt');
    await submit();
    expect(requests).toEqual([]);
    expect(errors(el)).toEqual(
      expect.arrayContaining([
        'Gib einen gültigen Hostnamen an.',
        'Gib einen Port von 1 bis 65535 an.',
        '„nope“ ist keine gültige E-Mail-Adresse.',
        '„kaputt“ ist keine gültige E-Mail-Adresse.',
      ]),
    );

    const tooMany = Array.from({ length: 21 }, (_, i) => `u${i}@example.org`).join(', ');
    type(el, '#channel-smtp-host', 'mail.example.org');
    type(el, '#channel-smtp-port', '587');
    type(el, '#channel-smtp-from', 'alerts@example.org');
    type(el, '#channel-smtp-to', tooMany);
    await submit();
    expect(errors(el)).toContain(TEXTE.alarme.kanalDialog.smtp.zuVieleEmpfaenger(20));

    // No username -> password is optional.
    type(el, '#channel-smtp-to', 'ops@example.org, ops@example.org');
    await submit();
    expect(requests[0]?.channel?.config).toMatchObject({
      case: 'smtp',
      value: { username: '', password: '', to: ['ops@example.org'] },
    });
  });

  it('shows mapped API error with detail, handles undefined response, and cancels cleanly', async () => {
    const failing = await setup(
      { channel: testDiscordChannel() },
      { error: new ConnectError('webhook rejected', Code.InvalidArgument) },
    );
    await failing.submit();
    expect(failing.ref.close).not.toHaveBeenCalled();
    expect(failing.el.querySelector('z-alert')?.textContent).toContain(TEXTE.alarme.fehler.ungueltig);
    expect(failing.el.querySelector('z-alert')?.textContent).toContain('webhook rejected');

    await failing.submit();
    expect(failing.ref.close).toHaveBeenCalledTimes(1);

    TestBed.resetTestingModule();
    const empty = await setup({ channel: testDiscordChannel() }, { returnUndefined: true });
    await empty.submit();
    expect(empty.ref.close).not.toHaveBeenCalled();
    expect(empty.el.querySelector('z-alert')?.textContent).toContain(TEXTE.alarme.kanalDialog.fehler);

    clickButton(empty.el, TEXTE.alarme.kanalDialog.abbrechen);
    expect(empty.ref.close).toHaveBeenCalledWith();
  });
});

