import type { ZBadgeStatus, ZSort } from 'zenit-ui';
import { SudoMode, type ServerUser } from '../../../gen/zenitdeck/api/v1/accounts_pb';
import { TEXTE } from '../../i18n/texte';

/** One row of the users table. */
export interface UserRow {
  readonly name: string;
  readonly uid: number;
  readonly comment: string;
  readonly primaryGroup: string;
  readonly groups: readonly string[];
  /** "docker, adm" or "–". */
  readonly groupsText: string;
  readonly home: string;
  readonly shell: string;
  readonly locked: boolean;
  readonly system: boolean;
  readonly protected: boolean;
  readonly sudo: SudoMode;
  readonly sudoText: string;
  readonly sudoStatus: ZBadgeStatus;
  readonly keyCount: number;
  readonly user: ServerUser;
}

/** Text and badge colour of a sudo mode. */
export function sudoView(mode: SudoMode): { text: string; status: ZBadgeStatus } {
  const S = TEXTE.accounts.sudo;
  switch (mode) {
    case SudoMode.PASSWORD:
      return { text: S.password, status: 'warning' };
    case SudoMode.NOPASSWD:
      return { text: S.nopasswd, status: 'danger' };
    default:
      return { text: S.none, status: 'neutral' };
  }
}

/** Maps the users of ListServerUsers to table rows. */
export function toUserRows(users: readonly ServerUser[]): UserRow[] {
  return users.map((u) => {
    const sudo = sudoView(u.sudo);
    return {
      name: u.name,
      uid: u.uid,
      comment: u.comment,
      primaryGroup: u.primaryGroup,
      groups: u.groups,
      groupsText: u.groups.length > 0 ? u.groups.join(', ') : '–',
      home: u.home,
      shell: u.shell,
      locked: u.locked,
      system: u.system,
      protected: u.protected,
      sudo: u.sudo,
      sudoText: sudo.text,
      sudoStatus: sudo.status,
      keyCount: u.managedKeyCount,
      user: u,
    };
  });
}

/** Rows whose name, comment or groups contain `search` (case-insensitive). */
export function filterUserRows(rows: readonly UserRow[], search: string): UserRow[] {
  const q = search.trim().toLowerCase();
  if (!q) {
    return [...rows];
  }
  return rows.filter(
    (r) =>
      r.name.toLowerCase().includes(q) ||
      r.comment.toLowerCase().includes(q) ||
      r.groups.some((g) => g.toLowerCase().includes(q)),
  );
}

/** Sorts by `sort` (name, uid, sudo, keys); default is uid ascending. */
export function sortUserRows(rows: readonly UserRow[], sort: ZSort | null): UserRow[] {
  const dir = sort?.direction === 'desc' ? -1 : 1;
  const key = sort?.key ?? 'uid';
  const primary = (a: UserRow, b: UserRow): number => {
    switch (key) {
      case 'name':
        return a.name.localeCompare(b.name);
      case 'sudo':
        return a.sudo - b.sudo;
      case 'keys':
        return a.keyCount - b.keyCount;
      default:
        return a.uid - b.uid;
    }
  };
  // Ties are always broken by name, ascending.
  return [...rows].sort((a, b) => dir * primary(a, b) || a.name.localeCompare(b.name));
}

/** Group changes between the current and the wanted supplementary groups. */
export function groupChanges(
  current: readonly string[],
  wanted: readonly string[],
): { add: string[]; remove: string[] } {
  const now = new Set(current);
  const next = new Set(wanted);
  return {
    add: [...next].filter((g) => !now.has(g)).sort(),
    remove: [...now].filter((g) => !next.has(g)).sort(),
  };
}

/** Byte length of a string in UTF-8. */
export function utf8Length(s: string): number {
  return new TextEncoder().encode(s).length;
}

/**
 * Checks a GECOS comment like the panel does: printable, no ':', no leading
 * or trailing blanks, at most `maxBytes`. Returns the German error or ''.
 */
export function commentError(comment: string, maxBytes: number): string {
  const V = TEXTE.accounts.validierung;
  if (utf8Length(comment) > maxBytes) {
    return V.kommentarZuLang(maxBytes);
  }
  // Control characters (C0, DEL, C1) and the passwd field separator.
  // eslint-disable-next-line no-control-regex
  if (/[:\u0000-\u001f\u007f-\u009f]/.test(comment)) {
    return V.kommentarZeichen;
  }
  if (comment.trim() !== comment) {
    return V.kommentarLeerzeichen;
  }
  return '';
}

/** Checks a fixed uid entered as text (empty = automatic). Returns the German error or ''. */
export function uidError(value: string, min: number, max: number): string {
  const v = value.trim();
  if (!v) {
    return '';
  }
  if (!/^\d+$/.test(v)) {
    return TEXTE.accounts.validierung.uidZahl;
  }
  const n = Number(v);
  return n < min || n > max ? TEXTE.accounts.validierung.uidBereich(min, max) : '';
}

/** Sudo mode as form value and back. */
export type SudoValue = 'none' | 'password' | 'nopasswd';

export function sudoToValue(mode: SudoMode): SudoValue {
  switch (mode) {
    case SudoMode.PASSWORD:
      return 'password';
    case SudoMode.NOPASSWD:
      return 'nopasswd';
    default:
      return 'none';
  }
}

export function valueToSudo(value: SudoValue): SudoMode {
  switch (value) {
    case 'password':
      return SudoMode.PASSWORD;
    case 'nopasswd':
      return SudoMode.NOPASSWD;
    default:
      return SudoMode.NONE;
  }
}
