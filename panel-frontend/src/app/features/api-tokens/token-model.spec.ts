import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { TEXTE } from '../../i18n/texte';
import { DEFAULT_API_TOKENS_SETTINGS as S } from './api-tokens-settings';
import { toCreateTokenParams } from './create-token-dialog';
import { testToken } from './testing';
import {
  roleOptions,
  roleText,
  toTokenRows,
  tokenNameError,
  tokenState,
  ttlOptions,
} from './token-model';

const T = TEXTE.apiTokens;
const now = new Date('2026-12-07T12:00:00Z');
const at = (days: number) => timestampFromDate(new Date(now.getTime() + days * 86_400_000));

describe('tokenState', () => {
  it.each([
    { name: 'active', token: testToken({ expiresAt: at(30) }, now), want: 'active' },
    { name: 'expiring', token: testToken({ expiresAt: at(2) }, now), want: 'expiring' },
    { name: 'expired', token: testToken({ expiresAt: at(-1) }, now), want: 'expired' },
    {
      name: 'exact expiry timestamp is expired',
      token: testToken({ expiresAt: at(0) }, now),
      want: 'expired',
    },
    {
      name: 'exact expiringSoon boundary is expiring',
      token: testToken({ expiresAt: at(S.expiringSoonDays) }, now),
      want: 'expiring',
    },
    {
      name: 'missing expiresAt is active',
      token: testToken({ expiresAt: undefined }, now),
      want: 'active',
    },
    {
      name: 'revoked beats expired',
      token: testToken({ expiresAt: at(-1), revokedAt: at(-2) }, now),
      want: 'revoked',
    },
  ])('$name', ({ token, want }) => {
    expect(tokenState(token, now, S.expiringSoonDays)).toBe(want);
  });
});

describe('roleText', () => {
  it.each([
    { role: Role.ADMIN, want: TEXTE.rollen.admin },
    { role: Role.OPERATOR, want: TEXTE.rollen.operator },
    { role: Role.READONLY, want: TEXTE.rollen.lesen },
    { role: Role.UNSPECIFIED, want: TEXTE.rollen.unbekannt },
    { role: 99 as Role, want: TEXTE.rollen.unbekannt },
  ])('maps role $role', ({ role, want }) => {
    expect(roleText(role)).toBe(want);
  });
});

describe('toTokenRows', () => {
  it('sorts working tokens first and marks who revoked', () => {
    const rows = toTokenRows(
      [
        testToken({ id: 'a', name: 'zeta', revokedAt: at(-1), revokedBy: 'root' }, now),
        testToken({ id: 'b', name: 'beta', expiresAt: at(-1) }, now),
        testToken(
          { id: 'c', name: 'alpha', dangerous: true, lastUsedAt: at(0), lastUsedIp: '10.0.0.5' },
          now,
        ),
      ],
      now,
      S,
      'de-DE',
    );
    expect(rows.map((r) => r.id)).toEqual(['c', 'b', 'a']);
    expect(rows[0]).toMatchObject({ dangerous: true, revocable: true, role: TEXTE.rollen.operator });
    expect(rows[0].lastUsed).toContain('10.0.0.5');
    expect(rows[1]).toMatchObject({ stateText: T.zustand.abgelaufen, revocable: false });
    expect(rows[1].lastUsed).toBe(T.nieBenutzt);
    expect(rows[2]).toMatchObject({
      stateText: T.zustand.widerrufenVon('root'),
      stateStatus: 'danger',
      revocable: false,
    });
  });

  it('handles self-revoked, missing revokedBy, missing expiresAt, expiring, and tie-break sorting', () => {
    const rows = toTokenRows(
      [
        testToken({ id: 'exp-soon', name: 'bravo', expiresAt: at(1) }, now),
        testToken({ id: 'active-no-exp', name: 'alpha', expiresAt: undefined }, now),
        testToken(
          { id: 'self-rev', name: 'same', username: 'ada', revokedAt: at(-1), revokedBy: 'ada' },
          now,
        ),
        testToken(
          { id: 'anon-rev', name: 'anon', revokedAt: at(-1), revokedBy: '' },
          now,
        ),
      ],
      now,
      S,
      'de-DE',
    );
    expect(rows.map((r) => r.id)).toEqual(['active-no-exp', 'exp-soon', 'anon-rev', 'self-rev']);
    expect(rows[0]).toMatchObject({
      state: 'active',
      stateText: T.zustand.aktiv,
      stateStatus: 'success',
      expires: '',
      revocable: true,
    });
    expect(rows[1]).toMatchObject({
      state: 'expiring',
      stateText: T.zustand.laeuftBaldAb,
      stateStatus: 'warning',
      revocable: true,
    });
    expect(rows[2]).toMatchObject({ state: 'revoked', stateText: T.zustand.widerrufen });
    expect(rows[3]).toMatchObject({ state: 'revoked', stateText: T.zustand.widerrufen });
  });
});

describe('roleOptions', () => {
  it.each([
    { role: Role.READONLY, want: [Role.READONLY] },
    { role: Role.OPERATOR, want: [Role.READONLY, Role.OPERATOR] },
    { role: Role.ADMIN, want: [Role.READONLY, Role.OPERATOR, Role.ADMIN] },
    { role: undefined, want: [] },
  ])('offers at most the own role ($role)', ({ role, want }) => {
    expect(roleOptions(role).map((o) => Number(o.value))).toEqual(want);
  });
});

describe('ttlOptions', () => {
  it('offers shorter lifetimes for dangerous tokens', () => {
    expect(ttlOptions(false, S).map((o) => o.label)).toContain('30 Tage');
    expect(ttlOptions(false, S).map((o) => o.label)).toContain('1 Jahr');
    expect(ttlOptions(true, S).map((o) => Number(o.value))).toEqual(S.dangerousTtlHours);
    expect(Math.max(...S.dangerousTtlHours)).toBeLessThanOrEqual(24);
  });
});

describe('tokenNameError', () => {
  it.each([
    { name: '', want: T.validierung.nameFehlt },
    { name: '   ', want: T.validierung.nameFehlt },
    { name: 'Laptop CLI', want: '' },
    { name: 'büro-pc:ada@home', want: '' },
    { name: 'bad/name', want: T.validierung.nameFormat(S.nameMaxLength) },
    { name: 'ü'.repeat(64), want: '' },
    { name: 'ü'.repeat(65), want: T.validierung.nameFormat(S.nameMaxLength) },
    { name: 'x'.repeat(65), want: T.validierung.nameFormat(S.nameMaxLength) },
  ])('"$name"', ({ name, want }) => {
    expect(tokenNameError(name, S)).toBe(want);
  });
});

describe('toCreateTokenParams', () => {
  it.each([
    { dangerous: false, hours: 720 },
    { dangerous: true, hours: 8 },
  ])('uses the lifetime of the mode (dangerous $dangerous)', ({ dangerous, hours }) => {
    const params = toCreateTokenParams(
      { name: ' ci ', role: '2', ttlHours: '720', dangerousTtlHours: '8', dangerous },
      now,
    );
    expect(params).toEqual({
      name: 'ci',
      role: Role.OPERATOR,
      dangerous,
      expiresAt: new Date(now.getTime() + hours * 3_600_000),
    });
  });
});
