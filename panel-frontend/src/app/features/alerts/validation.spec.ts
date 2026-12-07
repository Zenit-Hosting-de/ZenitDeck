import {
  firstInvalidAddress,
  isDiscordWebhook,
  isEmail,
  isEventKind,
  isHost,
  isMountpoint,
  isPort,
  isTelegramChat,
  isTelegramToken,
  isUnitPattern,
} from './validation';

type Case = readonly [string, boolean];

function table(name: string, fn: (v: string) => boolean, cases: readonly Case[]): void {
  describe(name, () => {
    it.each(cases)('%j -> %s', (value, ok) => {
      expect(fn(value)).toBe(ok);
    });
  });
}

table('isHost', isHost, [
  ['mail.example.org', true],
  ['localhost', true],
  ['10.0.0.25', true],
  ['::1', true],
  ['2001:db8::25', true],
  ['', false],
  ['mail example.org', false],
  ['-mail.example.org', false],
  ['999.1.1.1', false],
  ['mail.example.org;rm', false],
  ['a'.repeat(254), false],
]);

table('isPort', isPort, [
  ['25', true],
  ['587', true],
  ['65535', true],
  ['0', false],
  ['65536', false],
  ['58a', false],
  ['', false],
]);

table('isEmail', isEmail, [
  ['ops@example.org', true],
  ['first.last+tag@sub.example.de', true],
  ['ops@localhost', false],
  ['Ops <ops@example.org>', false],
  ['ops@@example.org', false],
  ['', false],
]);

table('isDiscordWebhook', isDiscordWebhook, [
  ['https://discord.com/api/webhooks/123456789/abcDEF_-123', true],
  ['http://discord.com/api/webhooks/1/abc', false],
  ['https://evil.example/api/webhooks/1/abc', false],
  ['https://discord.com/api/webhooks/1/abc?x=1', false],
  ['https://discord.com.evil.example/api/webhooks/1/abc', false],
]);

table('isTelegramToken', isTelegramToken, [
  ['123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw', true],
  ['123456789', false],
  [':AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw', false],
  ['123:short', false],
  ['123456789:AAHdqTcvCH1vGWJxfSe ofSAs0K5PALDsaw', false],
]);

table('isTelegramChat', isTelegramChat, [
  ['123456', true],
  ['-1001234567890', true],
  ['@zenit_alerts', true],
  ['@ab', false],
  ['zenit', false],
  ['', false],
]);

table('isMountpoint', isMountpoint, [
  ['/', true],
  ['/var/lib/docker', true],
  ['var', false],
  ['/var lib', false],
  ['/a/../b', false],
  ['', false],
]);

table('isUnitPattern', isUnitPattern, [
  ['nginx.service', true],
  ['*.timer', true],
  ['getty@tty[1-3].service', true],
  ['system-systemd\\x2dcryptsetup.slice', true],
  ['nginx service', false],
  ['$(reboot)', false],
  ['a;b', false],
]);

table('isEventKind', isEventKind, [
  ['metrics_dropped', true],
  ['unit_failed', true],
  ['Metrics', false],
  ['1abc', false],
  ['a-b', false],
]);

describe('firstInvalidAddress', () => {
  it.each([
    ['a@example.org, b@example.org', undefined],
    ['a@example.org\nb@example.org;c@example.org', undefined],
    ['a@example.org, nope', 'nope'],
    ['', undefined],
  ])('%j -> %j', (text, bad) => {
    expect(firstInvalidAddress(text)).toBe(bad);
  });
});
