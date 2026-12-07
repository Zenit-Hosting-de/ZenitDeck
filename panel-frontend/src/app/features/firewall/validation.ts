/**
 * Input rules of the firewall feature. They mirror the panel validation
 * (panel/internal/firewall/validate.go); the panel and the agent check every
 * value again, these checks only give early, precise feedback.
 */

/** One inclusive port range; `to` = `from` for a single port. */
export interface PortRangeValue {
  readonly from: number;
  readonly to: number;
}

/** Address family bits of a list of addresses (0 = none, 1 = IPv4, 2 = IPv6). */
export const FAMILY_NONE = 0;
export const FAMILY_V4 = 1;
export const FAMILY_V6 = 2;

/** Rule ids: [a-z0-9][a-z0-9-]{0,31}. */
export const RULE_ID_PATTERN = /^[a-z0-9][a-z0-9-]{0,31}$/;
/** Interface names as the kernel allows them (max. 15 characters). */
export const INTERFACE_PATTERN = /^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$/;
/** Characters a rule comment may contain. */
export const COMMENT_PATTERN = /^[A-Za-z0-9 _.,:/()+-]*$/;
/** Template names: letters, digits, space and ._- , starting alphanumeric. */
export const TEMPLATE_NAME_PATTERN = /^[A-Za-z0-9][A-Za-z0-9._ -]*$/;

const IPV4_OCTET = '(25[0-5]|2[0-4]\\d|1\\d\\d|[1-9]?\\d)';
const IPV4_PATTERN = new RegExp(`^${IPV4_OCTET}(\\.${IPV4_OCTET}){3}$`);

/** Splits a list typed by the user at commas, spaces and line breaks; drops empty entries. */
export function splitList(text: string): string[] {
  return text
    .split(/[\s,;]+/)
    .map((s) => s.trim())
    .filter((s) => s !== '');
}

/** True for a dotted IPv4 address without leading zeros. */
export function isIPv4(text: string): boolean {
  return IPV4_PATTERN.test(text);
}

/**
 * True for an IPv6 address in any RFC 4291 text form (with "::"
 * compression and an optional embedded IPv4 tail). Zones are not allowed.
 */
export function isIPv6(text: string): boolean {
  if (text.length < 2 || text.length > 45 || !/^[0-9A-Fa-f:.]+$/.test(text)) {
    return false;
  }
  let s = text;
  if (s.includes('.')) {
    const cut = s.lastIndexOf(':');
    if (cut < 0 || !isIPv4(s.slice(cut + 1))) {
      return false;
    }
    // The IPv4 tail counts as two groups.
    s = `${s.slice(0, cut + 1)}0:0`;
  }
  const hex = (g: string) => /^[0-9A-Fa-f]{1,4}$/.test(g);
  const halves = s.split('::');
  if (halves.length > 2) {
    return false;
  }
  if (halves.length === 2) {
    const left = halves[0] ? halves[0].split(':') : [];
    const right = halves[1] ? halves[1].split(':') : [];
    return left.every(hex) && right.every(hex) && left.length + right.length <= 7;
  }
  const groups = s.split(':');
  return groups.length === 8 && groups.every(hex);
}

/** Result of {@link parseAddress}. */
export interface AddressInfo {
  readonly family: typeof FAMILY_V4 | typeof FAMILY_V6;
  /** Prefix length; 32 or 128 for a plain address. */
  readonly bits: number;
}

/**
 * Parses an IPv4/IPv6 address or CIDR ("10.0.0.0/8", "2001:db8::/32").
 * Returns `undefined` if it is neither.
 */
export function parseAddress(text: string): AddressInfo | undefined {
  const [addr = '', prefix, extra] = text.split('/');
  if (extra !== undefined) {
    return undefined;
  }
  const family = isIPv4(addr) ? FAMILY_V4 : isIPv6(addr) ? FAMILY_V6 : undefined;
  if (family === undefined) {
    return undefined;
  }
  const max = family === FAMILY_V4 ? 32 : 128;
  if (prefix === undefined) {
    return { family, bits: max };
  }
  if (!/^\d{1,3}$/.test(prefix)) {
    return undefined;
  }
  const bits = Number(prefix);
  return bits <= max ? { family, bits } : undefined;
}

/** Outcome of {@link checkAddresses}. */
export type AddressCheck =
  | { readonly ok: true; readonly family: number; readonly addresses: string[] }
  | {
      readonly ok: false;
      readonly invalid?: string;
      readonly matchesAll?: string;
      readonly tooMany?: boolean;
    };

/** Validates a typed address list: every entry an address or CIDR, no /0, at most `max`. */
export function checkAddresses(text: string, max: number): AddressCheck {
  const entries = splitList(text);
  if (entries.length > max) {
    return { ok: false, tooMany: true };
  }
  let family = FAMILY_NONE;
  for (const entry of entries) {
    const info = parseAddress(entry);
    if (!info) {
      return { ok: false, invalid: entry };
    }
    if (info.bits === 0) {
      return { ok: false, matchesAll: entry };
    }
    family |= info.family;
  }
  return { ok: true, family, addresses: entries };
}

/** Outcome of {@link checkPorts}. */
export type PortCheck =
  | { readonly ok: true; readonly ranges: PortRangeValue[] }
  | { readonly ok: false; readonly invalid?: string; readonly tooMany?: boolean };

/**
 * Parses "22, 80, 8000-8100" into port ranges. Every port is 1..65535, a
 * range ascends; at most `max` entries.
 */
export function checkPorts(text: string, max: number): PortCheck {
  const entries = splitList(text);
  if (entries.length > max) {
    return { ok: false, tooMany: true };
  }
  const ranges: PortRangeValue[] = [];
  for (const entry of entries) {
    const m = /^(\d{1,5})(?:[-:](\d{1,5}))?$/.exec(entry);
    if (!m) {
      return { ok: false, invalid: entry };
    }
    const from = Number(m[1]);
    const to = m[2] === undefined ? from : Number(m[2]);
    if (from < 1 || from > 65535 || to < 1 || to > 65535 || to < from) {
      return { ok: false, invalid: entry };
    }
    ranges.push({ from, to });
  }
  return { ok: true, ranges };
}

/** Formats port ranges as "22, 8000-8100". */
export function formatPorts(ranges: readonly PortRangeValue[]): string {
  return ranges.map((r) => (r.to > r.from ? `${r.from}-${r.to}` : `${r.from}`)).join(', ');
}

/** True for a valid template name of at most `maxLength` characters. */
export function isTemplateName(name: string, maxLength: number): boolean {
  return name.length >= 1 && name.length <= maxLength && TEMPLATE_NAME_PATTERN.test(name);
}

/** True if `text` contains control characters other than line break and tab. */
export function hasControlCharacters(text: string): boolean {
  // eslint-disable-next-line no-control-regex
  return /[\u0000-\u0008\u000b-\u001f\u007f]/.test(text);
}
