import type { ZBadgeStatus } from 'zenit-ui';
import {
  KeySource,
  type AuthorizedKey,
  type ListAuthorizedKeysResponse,
  type SSHKey,
} from '../../../gen/zenitdeck/api/v1/accounts_pb';
import { TEXTE } from '../../i18n/texte';

/** Whether a managed key is on the server. */
export type ManagedKeyStatus = 'active' | 'pending' | 'removing';

/** One row of the "managed keys" table: a desired key, an observed one, or both. */
export interface ManagedKeyRow {
  readonly fingerprint: string;
  /** Library name, else the comment, else "Ohne Namen". */
  readonly name: string;
  readonly type: string;
  readonly comment: string;
  readonly sources: readonly KeySource[];
  readonly sourceTexts: readonly string[];
  readonly clusterIds: readonly string[];
  readonly status: ManagedKeyStatus;
  readonly statusText: string;
  readonly statusBadge: ZBadgeStatus;
  /** Library key id (server-level assignment), empty for inline keys. */
  readonly keyId: string;
  /** Inline line, empty for library keys. */
  readonly inlineLine: string;
  /** True if the key is set on server level (library or inline) and can be removed here. */
  readonly removable: boolean;
}

/** One row of the read-only "foreign keys" table. */
export interface ForeignKeyRow {
  readonly fingerprint: string;
  readonly type: string;
  readonly comment: string;
}

const SOURCE_ORDER = [KeySource.SERVER, KeySource.CLUSTER, KeySource.INLINE];

function sourceText(source: KeySource): string {
  const Q = TEXTE.accounts.schluessel.quellen;
  switch (source) {
    case KeySource.SERVER:
      return Q.server;
    case KeySource.CLUSTER:
      return Q.cluster;
    default:
      return Q.inline;
  }
}

function displayName(key: AuthorizedKey | undefined): string {
  return key?.keyName || key?.comment || TEXTE.accounts.schluessel.ohneName;
}

function statusView(status: ManagedKeyStatus): { text: string; badge: ZBadgeStatus } {
  const S = TEXTE.accounts.schluessel.status;
  switch (status) {
    case 'active':
      return { text: S.aktiv, badge: 'success' };
    case 'pending':
      return { text: S.ausstehend, badge: 'info' };
    default:
      return { text: S.entfernen, badge: 'warning' };
  }
}

/**
 * Merges the desired keys and the observed managed block by fingerprint:
 * desired and observed = present, desired only = pending, observed only =
 * removed with the next push. Desired keys first, in panel order.
 */
export function toManagedKeyRows(res: ListAuthorizedKeysResponse): ManagedKeyRow[] {
  const observed = new Map(res.managed.map((k) => [k.fingerprint, k]));
  const rows: ManagedKeyRow[] = [];
  const seen = new Set<string>();
  for (const d of res.desired) {
    const key = d.key;
    const fp = key?.fingerprint ?? '';
    if (!fp || seen.has(fp)) {
      continue;
    }
    seen.add(fp);
    const sources = SOURCE_ORDER.filter((s) => d.sources.includes(s));
    const status: ManagedKeyStatus = observed.has(fp) ? 'active' : 'pending';
    const view = statusView(status);
    const server = sources.includes(KeySource.SERVER);
    const inline = sources.includes(KeySource.INLINE);
    rows.push({
      fingerprint: fp,
      name: displayName(key),
      type: key?.type ?? '',
      comment: key?.comment ?? '',
      sources,
      sourceTexts: sources.map(sourceText),
      clusterIds: d.clusterIds,
      status,
      statusText: view.text,
      statusBadge: view.badge,
      keyId: server ? (key?.keyId ?? '') : '',
      inlineLine: inline ? (key?.publicKey ?? '') : '',
      removable: server || inline,
    });
  }
  for (const k of res.managed) {
    if (seen.has(k.fingerprint)) {
      continue;
    }
    seen.add(k.fingerprint);
    const view = statusView('removing');
    rows.push({
      fingerprint: k.fingerprint,
      name: displayName(k),
      type: k.type,
      comment: k.comment,
      sources: [],
      sourceTexts: [],
      clusterIds: [],
      status: 'removing',
      statusText: view.text,
      statusBadge: view.badge,
      keyId: '',
      inlineLine: '',
      removable: false,
    });
  }
  return rows;
}

/** Foreign entries of authorized_keys, read-only. */
export function toForeignKeyRows(res: ListAuthorizedKeysResponse): ForeignKeyRow[] {
  return res.foreign.map((k) => ({ fingerprint: k.fingerprint, type: k.type, comment: k.comment }));
}

/** The server-level state SetAuthorizedKeys replaces. */
export interface ServerLevelKeys {
  readonly keyIds: readonly string[];
  readonly inlineKeys: readonly string[];
}

/** Server-level library keys and inline keys of the user, from the desired keys. */
export function serverLevelKeys(rows: readonly ManagedKeyRow[]): ServerLevelKeys {
  return {
    keyIds: rows.filter((r) => r.keyId).map((r) => r.keyId),
    inlineKeys: rows.filter((r) => r.inlineLine).map((r) => r.inlineLine),
  };
}

/** State after removing `row` on server level (cluster assignments stay). */
export function withoutKey(current: ServerLevelKeys, row: ManagedKeyRow): ServerLevelKeys {
  return {
    keyIds: current.keyIds.filter((id) => !row.keyId || id !== row.keyId),
    inlineKeys: current.inlineKeys.filter((l) => !row.inlineLine || l !== row.inlineLine),
  };
}

/** State after adding the library key `keyId`. */
export function withKey(current: ServerLevelKeys, keyId: string): ServerLevelKeys {
  return current.keyIds.includes(keyId)
    ? current
    : { keyIds: [...current.keyIds, keyId], inlineKeys: current.inlineKeys };
}

/**
 * Library keys that can still be added: not expired and not yet effective
 * for the user (by fingerprint, so a key that arrives through a cluster is
 * not offered twice). Sorted by name.
 */
export function addableKeys(library: readonly SSHKey[], rows: readonly ManagedKeyRow[]): SSHKey[] {
  const present = new Set(rows.filter((r) => r.status !== 'removing').map((r) => r.fingerprint));
  return library
    .filter((k) => !k.expired && !present.has(k.fingerprint))
    .sort((a, b) => a.name.localeCompare(b.name));
}
