import type { ZBadgeStatus } from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import type { APIToken } from '../../../gen/zenitdeck/api/v1/tokens_pb';
import { formatDateTime, formatRelative, toDate } from '../../core/format';
import { TEXTE } from '../../i18n/texte';
import type { ApiTokensSettings } from './api-tokens-settings';

const T = TEXTE.apiTokens;

/** Lifecycle state of a token as the page shows it. */
export type TokenState = 'active' | 'expiring' | 'expired' | 'revoked';

/** One row of the token table. */
export interface TokenRow {
  readonly id: string;
  readonly name: string;
  readonly username: string;
  readonly prefix: string;
  readonly role: string;
  readonly dangerous: boolean;
  readonly state: TokenState;
  readonly stateText: string;
  readonly stateStatus: ZBadgeStatus;
  readonly expires: string;
  readonly lastUsed: string;
  /** Revoking makes sense only while the token still works. */
  readonly revocable: boolean;
}

/** German word of a role. */
export function roleText(role: Role): string {
  switch (role) {
    case Role.ADMIN:
      return TEXTE.rollen.admin;
    case Role.OPERATOR:
      return TEXTE.rollen.operator;
    case Role.READONLY:
      return TEXTE.rollen.lesen;
    default:
      return TEXTE.rollen.unbekannt;
  }
}

/** Roles a user may give a new token: their own role and the ones below it. */
export function roleOptions(userRole: Role | undefined): { value: string; label: string }[] {
  return [Role.READONLY, Role.OPERATOR, Role.ADMIN]
    .filter((r) => userRole !== undefined && r <= userRole)
    .map((r) => ({ value: String(r), label: roleText(r) }));
}

/** Lifetimes the dialog offers, normal or dangerous. */
export function ttlOptions(
  dangerous: boolean,
  settings: ApiTokensSettings,
): { value: string; label: string }[] {
  const hours = dangerous ? settings.dangerousTtlHours : settings.ttlHours;
  return hours.map((h) => ({ value: String(h), label: T.dauer(h) }));
}

/** Checks a token name like panel/internal/apitokens; returns the German error or ''. */
export function tokenNameError(name: string, settings: ApiTokensSettings): string {
  const trimmed = name.trim();
  if (!trimmed) {
    return T.validierung.nameFehlt;
  }
  const pattern = new RegExp(settings.namePattern, 'u');
  return [...trimmed].length <= settings.nameMaxLength && pattern.test(trimmed)
    ? ''
    : T.validierung.nameFormat(settings.nameMaxLength);
}

/** State of one token at `now`. */
export function tokenState(token: APIToken, now: Date, expiringSoonDays: number): TokenState {
  if (token.revokedAt) {
    return 'revoked';
  }
  const expires = toDate(token.expiresAt);
  if (expires && expires.getTime() <= now.getTime()) {
    return 'expired';
  }
  if (expires && expires.getTime() - now.getTime() <= expiringSoonDays * 86_400_000) {
    return 'expiring';
  }
  return 'active';
}

const STATUS: Record<TokenState, ZBadgeStatus> = {
  active: 'success',
  expiring: 'warning',
  expired: 'neutral',
  revoked: 'danger',
};

/** Rows of the token table, active tokens first, then by name. */
export function toTokenRows(
  tokens: readonly APIToken[],
  now: Date,
  settings: ApiTokensSettings,
  locale: string,
): TokenRow[] {
  const order: Record<TokenState, number> = { active: 0, expiring: 0, expired: 1, revoked: 2 };
  return tokens
    .map((t): TokenRow => {
      const state = tokenState(t, now, settings.expiringSoonDays);
      const expires = toDate(t.expiresAt);
      const used = toDate(t.lastUsedAt);
      let stateText: string = {
        active: T.zustand.aktiv,
        expiring: T.zustand.laeuftBaldAb,
        expired: T.zustand.abgelaufen,
        revoked: T.zustand.widerrufen,
      }[state];
      if (state === 'revoked' && t.revokedBy && t.revokedBy !== t.username) {
        stateText = T.zustand.widerrufenVon(t.revokedBy);
      }
      return {
        id: t.id,
        name: t.name,
        username: t.username,
        prefix: t.prefix,
        role: roleText(t.role),
        dangerous: t.dangerous,
        state,
        stateText,
        stateStatus: STATUS[state],
        expires: expires ? formatDateTime(expires, locale) : '',
        lastUsed: used
          ? T.zuletztVon(formatRelative(used, now, locale), t.lastUsedIp)
          : T.nieBenutzt,
        revocable: state === 'active' || state === 'expiring',
      };
    })
    .sort((a, b) => order[a.state] - order[b.state] || a.name.localeCompare(b.name));
}
