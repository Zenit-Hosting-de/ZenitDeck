import type { ZBadgeStatus } from 'zenit-ui';
import type { SSHKey, SSHKeyAssignment } from '../../../gen/zenitdeck/api/v1/accounts_pb';
import { formatDateTime, formatNumber, formatRelative, toDate } from '../../core/format';
import { fromTargetMessage, type KeyTarget } from './ssh-keys-api';
import type { SshKeysSettings } from './ssh-keys-settings';
import { TEXTE } from '../../i18n/texte';

/** Key types the parser understands (the panel's validator knows the same). */
export const KNOWN_KEY_TYPES: readonly string[] = [
  'ssh-ed25519',
  'sk-ssh-ed25519@openssh.com',
  'ecdsa-sha2-nistp256',
  'ecdsa-sha2-nistp384',
  'ecdsa-sha2-nistp521',
  'sk-ecdsa-sha2-nistp256@openssh.com',
  'ssh-rsa',
];

/** A public key line that passed the client-side checks. */
export interface ParsedKey {
  readonly type: string;
  /** Base64 part. */
  readonly base64: string;
  /** Decoded key blob (input of the fingerprint). */
  readonly blob: Uint8Array;
  readonly comment: string;
  readonly bits: number;
}

export type ParseResult =
  { readonly ok: true; readonly key: ParsedKey } | { readonly ok: false; readonly error: string };

type ParseSettings = Pick<SshKeysSettings, 'allowedKeyTypes' | 'minRsaBits' | 'publicKeyMaxLength'>;

const BASE64 = /^[A-Za-z0-9+/]+={0,2}$/;
const PRIVATE_MARKER = /-----BEGIN [A-Z ]*PRIVATE KEY-----/;

function decodeBase64(s: string): Uint8Array | undefined {
  if (!BASE64.test(s) || s.length % 4 !== 0) {
    return undefined;
  }
  try {
    const bin = atob(s);
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) {
      out[i] = bin.charCodeAt(i);
    }
    return out;
  } catch {
    return undefined;
  }
}

/** Reads the SSH wire-format strings ("uint32 length, bytes") of a key blob. */
function readStrings(blob: Uint8Array, count: number): Uint8Array[] | undefined {
  const view = new DataView(blob.buffer, blob.byteOffset, blob.byteLength);
  const out: Uint8Array[] = [];
  let pos = 0;
  for (let i = 0; i < count; i++) {
    if (pos + 4 > blob.length) {
      return undefined;
    }
    const len = view.getUint32(pos);
    pos += 4;
    if (pos + len > blob.length) {
      return undefined;
    }
    out.push(blob.subarray(pos, pos + len));
    pos += len;
  }
  return out;
}

/** Bit length of a big-endian unsigned integer (an mpint without sign byte counts the same). */
function bitLength(bytes: Uint8Array): number {
  let i = 0;
  while (i < bytes.length && bytes[i] === 0) {
    i++;
  }
  if (i === bytes.length) {
    return 0;
  }
  return (bytes.length - i - 1) * 8 + (32 - Math.clz32(bytes[i]));
}

/** Key size of the blob, by type. */
function keyBits(type: string, blob: Uint8Array): number | undefined {
  if (type === 'ssh-rsa') {
    const parts = readStrings(blob, 3);
    return parts ? bitLength(parts[2]) : undefined;
  }
  if (type.includes('ed25519')) {
    return 256;
  }
  const curve = /nistp(\d+)/.exec(type);
  return curve ? Number(curve[1]) : undefined;
}

/**
 * Checks one authorized_keys line the way the panel does, for feedback while
 * typing: exactly one line, no options, a known and allowed type, valid
 * base64 whose embedded type matches, RSA at least `minRsaBits`.
 */
export function parsePublicKey(input: string, settings: ParseSettings): ParseResult {
  const V = TEXTE.sshKeys.validierung;
  const fail = (error: string): ParseResult => ({ ok: false, error });
  const text = input.trim();
  if (!text) {
    return fail(V.schluesselFehlt);
  }
  if (PRIVATE_MARKER.test(text)) {
    return fail(V.privat);
  }
  if (/[\r\n]/.test(text)) {
    return fail(V.mehrzeilig);
  }
  if (text.length > settings.publicKeyMaxLength) {
    return fail(V.zuLang(settings.publicKeyMaxLength));
  }
  const [type, data, ...rest] = text.split(/[ \t]+/);
  if (!KNOWN_KEY_TYPES.includes(type)) {
    return fail(
      /[=,"]/.test(type) || KNOWN_KEY_TYPES.includes(data ?? '') ? V.optionen : V.unbekannt(type),
    );
  }
  if (!settings.allowedKeyTypes.includes(type)) {
    return fail(V.nichtErlaubt(type));
  }
  if (!data) {
    return fail(V.fehltDaten);
  }
  const blob = decodeBase64(data);
  if (!blob) {
    return fail(V.base64);
  }
  const head = readStrings(blob, 1);
  if (!head) {
    return fail(V.beschaedigt);
  }
  if (new TextDecoder().decode(head[0]) !== type) {
    return fail(V.typPasstNicht);
  }
  const bits = keyBits(type, blob);
  if (bits === undefined) {
    return fail(V.beschaedigt);
  }
  if (type === 'ssh-rsa' && bits < settings.minRsaBits) {
    return fail(V.rsaZuKlein(bits, settings.minRsaBits));
  }
  return { ok: true, key: { type, base64: data, blob, comment: rest.join(' '), bits } };
}

/** SHA256 fingerprint of a key blob in the OpenSSH form "SHA256:…" (base64 without padding). */
export async function fingerprint(blob: Uint8Array): Promise<string> {
  const digest = new Uint8Array(await crypto.subtle.digest('SHA-256', blob as BufferSource));
  let bin = '';
  for (const b of digest) {
    bin += String.fromCharCode(b);
  }
  return `SHA256:${btoa(bin).replace(/=+$/, '')}`;
}

/** State of a key's expiry. */
export type ExpiryKind = 'none' | 'valid' | 'soon' | 'expired';

export interface ExpiryView {
  readonly kind: ExpiryKind;
  readonly text: string;
  readonly status: ZBadgeStatus;
}

/** Expiry badge of a key: unlimited, valid until, expiring soon or expired. */
export function expiryView(
  expiresAt: Date | undefined,
  expired: boolean,
  now: Date,
  soonDays: number,
  locale: string,
): ExpiryView {
  const A = TEXTE.sshKeys.ablauf;
  if (expired || (expiresAt && expiresAt.getTime() <= now.getTime())) {
    return { kind: 'expired', text: A.abgelaufen, status: 'danger' };
  }
  if (!expiresAt) {
    return { kind: 'none', text: A.nie, status: 'neutral' };
  }
  if (expiresAt.getTime() - now.getTime() <= soonDays * 86_400_000) {
    return {
      kind: 'soon',
      text: A.bald(formatRelative(expiresAt, now, locale)),
      status: 'warning',
    };
  }
  return { kind: 'valid', text: A.gueltig(formatDateTime(expiresAt, locale)), status: 'success' };
}

/** One row of the library table. */
export interface KeyRow {
  readonly id: string;
  readonly name: string;
  readonly owner: string;
  readonly typeText: string;
  readonly fingerprint: string;
  readonly comment: string;
  readonly expiry: ExpiryView;
  readonly assignments: number;
  readonly key: SSHKey;
}

/** Library rows, sorted by name. */
export function toKeyRows(
  keys: readonly SSHKey[],
  now: Date,
  soonDays: number,
  locale: string,
): KeyRow[] {
  return keys
    .map((k) => ({
      id: k.id,
      name: k.name,
      owner: k.ownerUsername || TEXTE.sshKeys.ohneBesitzer,
      typeText: k.bits > 0 ? TEXTE.sshKeys.typBits(k.type, formatNumber(k.bits, locale)) : k.type,
      fingerprint: k.fingerprint,
      comment: k.comment,
      expiry: expiryView(toDate(k.expiresAt), k.expired, now, soonDays, locale),
      assignments: k.assignmentCount,
      key: k,
    }))
    .sort((a, b) => a.name.localeCompare(b.name));
}

/** One row of the assignments table. */
export interface AssignmentRow {
  /** Unique key: key id, target and unix user. */
  readonly key: string;
  readonly keyId: string;
  readonly keyName: string;
  readonly fingerprint: string;
  readonly target: KeyTarget;
  readonly targetKindText: string;
  readonly targetName: string;
  readonly unixUser: string;
  readonly createdText: string;
  readonly keyExpired: boolean;
}

/** Assignment rows, sorted by key name, target name and user; rows without target are dropped. */
export function toAssignmentRows(
  assignments: readonly SSHKeyAssignment[],
  locale: string,
): AssignmentRow[] {
  const rows: AssignmentRow[] = [];
  for (const a of assignments) {
    const target = fromTargetMessage(a.target);
    if (!target) {
      continue;
    }
    const created = toDate(a.createdAt);
    rows.push({
      key: `${a.keyId}|${target.kind}:${target.id}|${a.unixUser}`,
      keyId: a.keyId,
      keyName: a.keyName,
      fingerprint: a.fingerprint,
      target,
      targetKindText: TEXTE.sshKeys.zielArt[target.kind],
      targetName: a.targetName || target.id,
      unixUser: a.unixUser,
      createdText: created
        ? TEXTE.sshKeys.angelegtVon(a.createdBy || '–', formatDateTime(created, locale))
        : '–',
      keyExpired: a.keyExpired,
    });
  }
  return rows.sort(
    (x, y) =>
      x.keyName.localeCompare(y.keyName) ||
      x.targetName.localeCompare(y.targetName) ||
      x.unixUser.localeCompare(y.unixUser),
  );
}

/** Value of an `<input type="date">` ("2026-12-31") as the end of that local day; `undefined` if invalid. */
export function fromDateInputValue(value: string): Date | undefined {
  const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(value);
  if (!m) {
    return undefined;
  }
  const date = new Date(Number(m[1]), Number(m[2]) - 1, Number(m[3]), 23, 59, 59);
  return date.getMonth() === Number(m[2]) - 1 ? date : undefined;
}

/** Checks an optional expiry date input; returns the German error or ''. */
export function expiryError(value: string, now: Date, maxDays: number): string {
  const V = TEXTE.sshKeys.validierung;
  if (!value) {
    return '';
  }
  const date = fromDateInputValue(value);
  if (!date) {
    return V.ablaufFormat;
  }
  if (date.getTime() <= now.getTime()) {
    return V.ablaufVergangen;
  }
  return date.getTime() - now.getTime() > maxDays * 86_400_000 ? V.ablaufZuWeit(maxDays) : '';
}
