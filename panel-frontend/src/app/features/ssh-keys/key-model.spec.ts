import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import {
  expiryError,
  expiryView,
  fingerprint,
  fromDateInputValue,
  parsePublicKey,
  toAssignmentRows,
  toKeyRows,
} from './key-model';
import { DEFAULT_SSH_KEYS_SETTINGS } from './ssh-keys-settings';
import {
  ECDSA_B64,
  ED25519_B64,
  ED25519_FP,
  rsaKey,
  sshBlob,
  testAssignment,
  testKey,
} from './testing';
import { TEXTE } from '../../i18n/texte';

const V = TEXTE.sshKeys.validierung;
const S = DEFAULT_SSH_KEYS_SETTINGS;

describe('parsePublicKey', () => {
  it.each([
    {
      name: 'ed25519 with comment',
      line: `ssh-ed25519 ${ED25519_B64} ada@laptop`,
      type: 'ssh-ed25519',
      bits: 256,
      comment: 'ada@laptop',
    },
    {
      name: 'ed25519 without comment',
      line: `  ssh-ed25519 ${ED25519_B64}  `,
      type: 'ssh-ed25519',
      bits: 256,
      comment: '',
    },
    {
      name: 'comment with blanks',
      line: `ssh-ed25519 ${ED25519_B64} Ada  Laptop`,
      type: 'ssh-ed25519',
      bits: 256,
      comment: 'Ada Laptop',
    },
    {
      name: 'ecdsa',
      line: `ecdsa-sha2-nistp256 ${ECDSA_B64} x`,
      type: 'ecdsa-sha2-nistp256',
      bits: 256,
      comment: 'x',
    },
    { name: 'rsa 4096', line: `ssh-rsa ${rsaKey(4096)}`, type: 'ssh-rsa', bits: 4096, comment: '' },
  ])('accepts $name', ({ line, type, bits, comment }) => {
    const result = parsePublicKey(line, S);
    expect(result.ok).toBe(true);
    if (result.ok) {
      expect(result.key.type).toBe(type);
      expect(result.key.bits).toBe(bits);
      expect(result.key.comment).toBe(comment);
    }
  });

  it.each([
    { name: 'empty', line: '   ', error: V.schluesselFehlt },
    {
      name: 'private key',
      line: '-----BEGIN OPENSSH PRIVATE KEY-----\nb3Bl\n-----END OPENSSH PRIVATE KEY-----',
      error: V.privat,
    },
    {
      name: 'two lines',
      line: `ssh-ed25519 ${ED25519_B64}\nssh-ed25519 ${ED25519_B64}`,
      error: V.mehrzeilig,
    },
    {
      name: 'too long',
      line: `ssh-ed25519 ${'A'.repeat(20000)}`,
      error: V.zuLang(S.publicKeyMaxLength),
    },
    { name: 'options', line: `from="10.0.0.1" ssh-ed25519 ${ED25519_B64}`, error: V.optionen },
    { name: 'option without value', line: `no-pty ssh-ed25519 ${ED25519_B64}`, error: V.optionen },
    { name: 'unknown type', line: `ssh-dss ${ED25519_B64}`, error: V.unbekannt('ssh-dss') },
    { name: 'missing data', line: 'ssh-ed25519', error: V.fehltDaten },
    { name: 'bad base64', line: 'ssh-ed25519 AAAA$$$$', error: V.base64 },
    { name: 'type mismatch', line: `ssh-rsa ${ED25519_B64}`, error: V.typPasstNicht },
    {
      name: 'truncated',
      line: `ssh-ed25519 ${sshBlob('ssh-ed25519').slice(0, 8)}`,
      error: V.beschaedigt,
    },
    { name: 'small rsa', line: `ssh-rsa ${rsaKey(2048)}`, error: V.rsaZuKlein(2048, 3072) },
  ])('rejects $name', ({ line, error }) => {
    expect(parsePublicKey(line, S)).toEqual({ ok: false, error });
  });

  it('rejects types the panel does not allow', () => {
    const result = parsePublicKey(`ssh-rsa ${rsaKey(4096)}`, {
      ...S,
      allowedKeyTypes: ['ssh-ed25519'],
    });
    expect(result).toEqual({ ok: false, error: V.nichtErlaubt('ssh-rsa') });
  });
});

describe('fingerprint', () => {
  it('matches the OpenSSH SHA256 fingerprint', async () => {
    const result = parsePublicKey(`ssh-ed25519 ${ED25519_B64}`, S);
    expect(result.ok).toBe(true);
    if (result.ok) {
      expect(await fingerprint(result.key.blob)).toBe(ED25519_FP);
    }
  });
});

describe('expiryView', () => {
  const now = new Date('2026-12-07T12:00:00Z');
  it.each([
    { name: 'none', at: undefined, expired: false, kind: 'none', status: 'neutral' },
    { name: 'expired flag', at: undefined, expired: true, kind: 'expired', status: 'danger' },
    {
      name: 'past',
      at: new Date('2026-12-01T00:00:00Z'),
      expired: false,
      kind: 'expired',
      status: 'danger',
    },
    {
      name: 'soon',
      at: new Date('2026-12-10T00:00:00Z'),
      expired: false,
      kind: 'soon',
      status: 'warning',
    },
    {
      name: 'later',
      at: new Date('2027-06-01T00:00:00Z'),
      expired: false,
      kind: 'valid',
      status: 'success',
    },
  ])('$name', ({ at, expired, kind, status }) => {
    const view = expiryView(at, expired, now, 14, 'de-DE');
    expect(view.kind).toBe(kind);
    expect(view.status).toBe(status);
  });

  it('formats the texts', () => {
    expect(expiryView(new Date('2027-06-01T10:00:00Z'), false, now, 14, 'de-DE').text).toMatch(
      /^Bis 01\.06\.2027/,
    );
    expect(expiryView(new Date('2026-12-10T12:00:00Z'), false, now, 14, 'de-DE').text).toBe(
      'Läuft in 3 Tagen ab',
    );
  });
});

describe('toKeyRows', () => {
  it('sorts by name and formats owner, type and bits', () => {
    const rows = toKeyRows(
      [
        testKey({ id: 'b', name: 'zeta', ownerUsername: '' }),
        testKey({ id: 'a', name: 'alpha', type: 'ssh-rsa', bits: 4096 }),
      ],
      new Date(),
      14,
      'de-DE',
    );
    expect(rows.map((r) => r.id)).toEqual(['a', 'b']);
    expect(rows[0].typeText).toBe('ssh-rsa (4.096 Bit)');
    expect(rows[1].owner).toBe(TEXTE.sshKeys.ohneBesitzer);
  });
});

describe('toAssignmentRows', () => {
  it('maps targets and sorts by key, target and user', () => {
    const rows = toAssignmentRows(
      [
        testAssignment({ unixUser: 'zed' }),
        testAssignment({ targetName: 'prod' }, { kind: 'cluster', id: 'c1' }),
        testAssignment({
          unixUser: 'ada',
          createdAt: timestampFromDate(new Date('2026-12-02T10:00:00Z')),
        }),
      ],
      'de-DE',
    );
    expect(rows.map((r) => `${r.targetKindText}:${r.targetName}:${r.unixUser}`)).toEqual([
      'Cluster:prod:deploy',
      'Server:web-01:ada',
      'Server:web-01:zed',
    ]);
    expect(rows[1].target).toEqual({ kind: 'server', id: 'srv-1' });
    expect(rows[1].createdText).toMatch(/^02\.12\.2026, \d\d:\d\d von admin$/);
    expect(new Set(rows.map((r) => r.key)).size).toBe(3);
  });

  it('drops assignments without target', () => {
    const a = testAssignment();
    a.target = undefined;
    expect(toAssignmentRows([a], 'de-DE')).toEqual([]);
  });
});

describe('expiry date input', () => {
  const now = new Date(2026, 11, 7, 12, 0);
  it.each([
    { value: '', want: '' },
    { value: '2027-01-31', want: '' },
    { value: '2026-12-06', want: V.ablaufVergangen },
    { value: '2040-01-01', want: V.ablaufZuWeit(3650) },
    { value: '2026-02-31', want: V.ablaufFormat },
    { value: 'morgen', want: V.ablaufFormat },
  ])('"$value"', ({ value, want }) => {
    expect(expiryError(value, now, 3650)).toBe(want);
  });

  it('uses the end of the local day', () => {
    expect(fromDateInputValue('2027-01-31')).toEqual(new Date(2027, 0, 31, 23, 59, 59));
  });
});
