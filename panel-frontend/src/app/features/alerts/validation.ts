/**
 * Input checks of the rule and channel dialogs (SECURITY.md 4.3: validate
 * every parameter strictly on the client too; the panel checks again).
 * Pure functions, so they are table-tested without forms.
 */

const LABEL = '[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?';
const HOSTNAME = new RegExp(`^${LABEL}(\\.${LABEL})*$`);
const IPV4 = /^(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(\.(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}$/;
const IPV6 = /^[0-9A-Fa-f:.]+$/;

/** Hostname (RFC 1123), IPv4 or IPv6 address, at most `maxLength` characters. */
export function isHost(value: string, maxLength = 253): boolean {
  if (value === '' || value.length > maxLength) {
    return false;
  }
  if (value.includes(':')) {
    return IPV6.test(value) && (value.match(/:/g)?.length ?? 0) >= 2;
  }
  return IPV4.test(value) || (HOSTNAME.test(value) && !/^\d+(\.\d+)*$/.test(value));
}

/** TCP port 1..65535 as text. */
export function isPort(value: string): boolean {
  if (!/^\d{1,5}$/.test(value.trim())) {
    return false;
  }
  const port = Number(value);
  return port >= 1 && port <= 65535;
}

const EMAIL =
  /^[A-Za-z0-9.!#$%&'*+/=?^_`{|}~-]+@[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)+$/;

/** A plain e-mail address (no display name), at most `maxLength` characters. */
export function isEmail(value: string, maxLength = 254): boolean {
  return value.length <= maxLength && EMAIL.test(value);
}

/** Splits a recipient list at commas, semicolons and whitespace. */
export function splitAddresses(text: string): string[] {
  return text.split(/[\s,;]+/).filter((a) => a !== '');
}

/** The first entry of a recipient list that is not a valid address, or undefined. */
export function firstInvalidAddress(text: string, maxLength = 254): string | undefined {
  return splitAddresses(text).find((a) => !isEmail(a, maxLength));
}

const DISCORD_WEBHOOK = /^https:\/\/discord\.com\/api\/webhooks\/\d{1,25}\/[A-Za-z0-9_-]{1,100}$/;

/** A Discord webhook URL: https://discord.com/api/webhooks/<id>/<token>. */
export function isDiscordWebhook(value: string): boolean {
  return DISCORD_WEBHOOK.test(value);
}

const TELEGRAM_TOKEN = /^\d{1,20}:[A-Za-z0-9_-]{20,100}$/;

/** A Telegram bot token "<bot id>:<secret>". */
export function isTelegramToken(value: string): boolean {
  return TELEGRAM_TOKEN.test(value);
}

const TELEGRAM_CHAT = /^(-?\d{1,20}|@[A-Za-z][A-Za-z0-9_]{3,31})$/;

/** A Telegram chat id (numeric, groups negative) or @channelusername. */
export function isTelegramChat(value: string): boolean {
  return TELEGRAM_CHAT.test(value);
}

// Whitespace and C0 control characters are excluded via \p{Cc}.
const MOUNTPOINT = /^\/[^\s\p{Cc}]*$/u;

/** An absolute mountpoint without whitespace or control characters. */
export function isMountpoint(value: string, maxLength = 256): boolean {
  return value.length <= maxLength && MOUNTPOINT.test(value) && !value.includes('/../');
}

const UNIT_PATTERN = /^[A-Za-z0-9@._:\\*?[\]-]+$/;

/** A systemd unit name or shell glob (*, ?, [...]). */
export function isUnitPattern(value: string, maxLength = 256): boolean {
  return value.length <= maxLength && UNIT_PATTERN.test(value);
}

const EVENT_KIND = /^[a-z][a-z0-9_]*$/;

/** An agent event kind such as "metrics_dropped". */
export function isEventKind(value: string, maxLength = 64): boolean {
  return value.length <= maxLength && EVENT_KIND.test(value);
}
