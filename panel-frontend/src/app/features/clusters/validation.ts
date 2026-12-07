/**
 * Input rules of the clusters feature. They mirror the panel validation
 * (panel/internal/clustertypes and panel/internal/drift); the panel checks
 * every value again.
 */

/** Cluster and item names: 1..63 characters [A-Za-z0-9._-], starting alphanumeric. */
export const CLUSTER_NAME_PATTERN = /^[A-Za-z0-9][A-Za-z0-9._-]*$/;

/** Free-form roles such as "web", "db-primary" or "zone.a" (max. 32 characters). */
export const ROLE_PATTERN = /^[a-z0-9][a-z0-9._-]{0,31}$/;

/** sysctl keys in dotted or slash notation, e.g. "net.ipv4.ip_forward". */
const SYSCTL_KEY_PATTERN = /^[a-z0-9_-]+([./][a-z0-9_-]+)+$/;

/** Package names of Debian, RPM and Arch with an optional ":arch" qualifier. */
export const PACKAGE_NAME_PATTERN = /^[A-Za-z0-9][A-Za-z0-9+._@-]{0,127}(:[a-z0-9_]{1,16})?$/;

const HOST_LABEL = '[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?';
const HOSTNAME_PATTERN = new RegExp(`^${HOST_LABEL}(\\.${HOST_LABEL})*\\.?$`);
const IPV4_PATTERN = /^(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(\.(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}$/;
const IPV6_PATTERN = /^[0-9A-Fa-f:.]+$/;

/** True for a valid cluster or item name of at most `maxLength` characters. */
export function isClusterName(name: string, maxLength: number): boolean {
  return name.length >= 1 && name.length <= maxLength && CLUSTER_NAME_PATTERN.test(name);
}

/** Result of {@link parseRoles}. */
export type RolesResult =
  | { readonly ok: true; readonly roles: string[] }
  | { readonly ok: false; readonly invalid?: string; readonly tooMany?: boolean };

/**
 * Parses "web, db-primary" into sorted, unique roles. Fails on the first
 * invalid role or when more than `max` remain.
 */
export function parseRoles(text: string, max: number): RolesResult {
  const roles: string[] = [];
  for (const raw of text.split(/[,\s]+/)) {
    const role = raw.trim();
    if (role === '') {
      continue;
    }
    if (!ROLE_PATTERN.test(role)) {
      return { ok: false, invalid: role };
    }
    if (!roles.includes(role)) {
      roles.push(role);
    }
  }
  if (roles.length > max) {
    return { ok: false, tooMany: true };
  }
  return { ok: true, roles: roles.sort() };
}

/** Normalizes a sysctl key to the dotted notation. */
export function normalizeSysctlKey(key: string): string {
  return key.trim().replaceAll('/', '.');
}

/** True for a valid sysctl key (dotted or slash notation, max. 128 characters). */
export function isSysctlKey(key: string): boolean {
  const k = key.trim();
  return k.length <= 128 && SYSCTL_KEY_PATTERN.test(k) && !k.includes('..');
}

/** True for a sysctl value without line breaks and control characters. */
export function isSysctlValue(value: string, maxLength: number): boolean {
  // eslint-disable-next-line no-control-regex
  return value.length <= maxLength && !/[\u0000-\u0008\u000a-\u001f\u007f]/.test(value);
}

/** True for a time server: host name, IPv4 or IPv6 address. */
export function isTimeServer(value: string): boolean {
  const v = value.trim();
  if (v === '' || v.length > 253) {
    return false;
  }
  if (v.includes(':')) {
    return IPV6_PATTERN.test(v) && !v.includes('%');
  }
  if (/^[\d.]+$/.test(v)) {
    return IPV4_PATTERN.test(v);
  }
  return HOSTNAME_PATTERN.test(v);
}

/** True for a valid package name. */
export function isPackageName(name: string): boolean {
  return PACKAGE_NAME_PATTERN.test(name);
}

/** Splits a list with one entry per line (commas and blanks also separate). */
export function parseList(text: string): string[] {
  return text
    .split(/[\s,]+/)
    .map((s) => s.trim())
    .filter((s) => s !== '');
}
