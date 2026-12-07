/**
 * Network and schedule checks of the provisioning wizard. They mirror the
 * panel validation of the k3s/RKE2 configuration
 * (panel/internal/clustertypes/kubedist/config.go); the panel checks every
 * value again.
 */

const IPV4_OCTET = '(25[0-5]|2[0-4]\\d|1\\d\\d|[1-9]?\\d)';
const IPV4_PATTERN = new RegExp(`^${IPV4_OCTET}(\\.${IPV4_OCTET}){3}$`);
const HOST_LABEL = '[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?';
const HOSTNAME_PATTERN = new RegExp(`^${HOST_LABEL}(\\.${HOST_LABEL})*$`);

/** A parsed IPv4 or IPv6 address as a big integer of 32 or 128 bits. */
export interface ParsedIp {
  readonly v6: boolean;
  readonly value: bigint;
}

/** A parsed CIDR prefix. */
export interface ParsedCidr {
  readonly ip: ParsedIp;
  readonly bits: number;
}

/** Parses an IPv4 address in dotted notation. */
function parseIpv4(text: string): bigint | undefined {
  if (!IPV4_PATTERN.test(text)) {
    return undefined;
  }
  return text.split('.').reduce((acc, part) => (acc << 8n) | BigInt(Number(part)), 0n);
}

/** Parses an IPv6 address (with "::" compression, without zone). */
function parseIpv6(text: string): bigint | undefined {
  if (!/^[0-9A-Fa-f:]+$/.test(text) || text.length > 39) {
    return undefined;
  }
  const halves = text.split('::');
  if (halves.length > 2) {
    return undefined;
  }
  const groups = (part: string): string[] | undefined => {
    if (part === '') {
      return [];
    }
    const g = part.split(':');
    return g.every((x) => /^[0-9A-Fa-f]{1,4}$/.test(x)) ? g : undefined;
  };
  const head = groups(halves[0]);
  const tail = halves.length === 2 ? groups(halves[1]) : [];
  if (!head || !tail) {
    return undefined;
  }
  const count = head.length + tail.length;
  if (halves.length === 1 ? count !== 8 : count > 7) {
    return undefined;
  }
  const all = [...head, ...Array<string>(8 - count).fill('0'), ...tail];
  return all.reduce((acc, g) => (acc << 16n) | BigInt(parseInt(g, 16)), 0n);
}

/** Parses an IPv4 or IPv6 address; `undefined` if it is none. */
export function parseIp(text: string): ParsedIp | undefined {
  const t = text.trim();
  const v4 = parseIpv4(t);
  if (v4 !== undefined) {
    return { v6: false, value: v4 };
  }
  const v6 = t.includes(':') ? parseIpv6(t) : undefined;
  return v6 !== undefined ? { v6: true, value: v6 } : undefined;
}

/** Parses "10.42.0.0/16" or "fd00::/56"; `undefined` if it is no valid prefix. */
export function parseCidr(text: string): ParsedCidr | undefined {
  const t = text.trim();
  const slash = t.indexOf('/');
  if (slash <= 0 || !/^\d{1,3}$/.test(t.slice(slash + 1))) {
    return undefined;
  }
  const ip = parseIp(t.slice(0, slash));
  const bits = Number(t.slice(slash + 1));
  if (!ip || bits > (ip.v6 ? 128 : 32)) {
    return undefined;
  }
  return { ip, bits };
}

function width(ip: ParsedIp): number {
  return ip.v6 ? 128 : 32;
}

/** True if the host bits of the prefix are zero. */
export function isCanonicalCidr(c: ParsedCidr): boolean {
  const hostBits = BigInt(width(c.ip) - c.bits);
  return (c.ip.value & ((1n << hostBits) - 1n)) === 0n;
}

/** True if `ip` lies inside the prefix `c`. */
export function cidrContains(c: ParsedCidr, ip: ParsedIp): boolean {
  if (c.ip.v6 !== ip.v6) {
    return false;
  }
  const shift = BigInt(width(ip) - c.bits);
  return c.ip.value >> shift === ip.value >> shift;
}

/** True if the two prefixes share at least one address. */
export function cidrOverlap(a: ParsedCidr, b: ParsedCidr): boolean {
  if (a.ip.v6 !== b.ip.v6) {
    return false;
  }
  const shorter = a.bits <= b.bits ? a : b;
  const other = shorter === a ? b : a;
  return cidrContains(shorter, other.ip);
}

/** Why a CIDR was rejected. */
export type CidrProblem = 'invalid' | 'hostBits' | 'prefixLength';

/**
 * Checks a network prefix like the panel: valid CIDR, host bits zero, IPv4
 * prefix length between `minBits4` and `maxBits4`, IPv6 between /48 and /112.
 */
export function checkCidr(
  text: string,
  minBits4: number,
  maxBits4: number,
): CidrProblem | undefined {
  const c = parseCidr(text);
  if (!c) {
    return 'invalid';
  }
  if (!isCanonicalCidr(c)) {
    return 'hostBits';
  }
  const [min, max] = c.ip.v6 ? [48, 112] : [minBits4, maxBits4];
  return c.bits < min || c.bits > max ? 'prefixLength' : undefined;
}

/** True for a DNS name or an IP address (TLS SANs, S3 endpoint host). */
export function isHostOrIp(text: string): boolean {
  const t = text.trim();
  return t.length > 0 && t.length <= 253 && (parseIp(t) !== undefined || HOSTNAME_PATTERN.test(t));
}

/** True for "host" or "host:port" without scheme (S3 endpoint). */
export function isEndpoint(text: string): boolean {
  const t = text.trim();
  if (t.includes('://') || t.includes('/')) {
    return false;
  }
  const bracketed = /^\[([0-9A-Fa-f:]+)\](?::(\d{1,5}))?$/.exec(t);
  if (bracketed) {
    return parseIp(bracketed[1])?.v6 === true && portOk(bracketed[2]);
  }
  const m = /^([^:]+)(?::(\d{1,5}))?$/.exec(t);
  return !!m && isHostOrIp(m[1]) && portOk(m[2]);
}

function portOk(port: string | undefined): boolean {
  return port === undefined || (Number(port) >= 1 && Number(port) <= 65535);
}

/** True for "https://host:port" (fixed registration address). */
export function isServerUrl(text: string): boolean {
  const m = /^https:\/\/(\[[0-9A-Fa-f:]+\]|[^/:[\]]+):(\d{1,5})\/?$/.exec(text.trim());
  if (!m) {
    return false;
  }
  const host = m[1].startsWith('[') ? m[1].slice(1, -1) : m[1];
  return (m[1].startsWith('[') ? parseIp(host)?.v6 === true : isHostOrIp(host)) && portOk(m[2]);
}

const CRON_FIELD = /^(\*|\d{1,2}(-\d{1,2})?)(\/\d{1,2})?(,(\*|\d{1,2}(-\d{1,2})?)(\/\d{1,2})?)*$/;

/** True for a five-field cron expression with numbers, ranges, lists and steps. */
export function isCron5(text: string): boolean {
  const fields = text.trim().split(/\s+/);
  return fields.length === 5 && fields.every((f) => CRON_FIELD.test(f));
}

/** True for a valid Kubernetes node name (derived from the server name). */
export function isNodeName(name: string): boolean {
  const n = name.toLowerCase();
  return n.length >= 1 && n.length <= 63 && /^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$/.test(n);
}
