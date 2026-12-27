import { KeySource } from '../../../gen/zenitdeck/api/v1/accounts_pb';
import { testKey } from '../ssh-keys/testing';
import {
  addableKeys,
  serverLevelKeys,
  toForeignKeyRows,
  toManagedKeyRows,
  withKey,
  withoutKey,
} from './authorized-keys-model';
import { testAuthorizedKey, testDesired, testKeysResponse } from './testing';
import { TEXTE } from '../../i18n/texte';

const K = TEXTE.accounts.schluessel;

const serverKey = testAuthorizedKey({ fingerprint: 'SHA256:srv', keyId: 'k-srv', keyName: 'srv' });
const clusterKey = testAuthorizedKey({ fingerprint: 'SHA256:cl', keyId: 'k-cl', keyName: 'cl' });
const inlineKey = testAuthorizedKey({
  fingerprint: 'SHA256:in',
  keyId: '',
  keyName: '',
  comment: 'ci@runner',
  publicKey: 'ssh-ed25519 BBBB ci@runner',
});
const stale = testAuthorizedKey({ fingerprint: 'SHA256:old', keyId: '', keyName: '', comment: '' });

const response = testKeysResponse({
  desired: [
    testDesired(serverKey, [KeySource.SERVER]),
    testDesired(clusterKey, [KeySource.CLUSTER], ['c1']),
    testDesired(inlineKey, [KeySource.INLINE]),
  ],
  managed: [serverKey, clusterKey, stale],
  foreign: [testAuthorizedKey({ fingerprint: 'SHA256:foreign', publicKey: '', keyId: '' })],
  inSync: false,
});

describe('toManagedKeyRows', () => {
  const rows = toManagedKeyRows(response);

  it.each([
    {
      fp: 'SHA256:srv',
      name: 'srv',
      status: 'active',
      removable: true,
      sources: [K.quellen.server],
    },
    {
      fp: 'SHA256:cl',
      name: 'cl',
      status: 'active',
      removable: false,
      sources: [K.quellen.cluster],
    },
    {
      fp: 'SHA256:in',
      name: 'ci@runner',
      status: 'pending',
      removable: true,
      sources: [K.quellen.inline],
    },
    { fp: 'SHA256:old', name: K.ohneName, status: 'removing', removable: false, sources: [] },
  ])('$fp', ({ fp, name, status, removable, sources }) => {
    const row = rows.find((r) => r.fingerprint === fp)!;
    expect(row.name).toBe(name);
    expect(row.status).toBe(status);
    expect(row.removable).toBe(removable);
    expect(row.sourceTexts).toEqual(sources);
  });

  it('keeps desired order and appends observed-only keys', () => {
    expect(rows.map((r) => r.fingerprint)).toEqual([
      'SHA256:srv',
      'SHA256:cl',
      'SHA256:in',
      'SHA256:old',
    ]);
  });

  it('a key from server and cluster is removable on server level only', () => {
    const both = toManagedKeyRows(
      testKeysResponse({
        desired: [testDesired(serverKey, [KeySource.CLUSTER, KeySource.SERVER])],
      }),
    )[0];
    expect(both.sourceTexts).toEqual([K.quellen.server, K.quellen.cluster]);
    expect(both.removable).toBe(true);
    expect(both.keyId).toBe('k-srv');
  });
});

describe('server-level key changes', () => {
  const rows = toManagedKeyRows(response);
  const current = serverLevelKeys(rows);

  it('collects library and inline keys of server level', () => {
    expect(current).toEqual({ keyIds: ['k-srv'], inlineKeys: ['ssh-ed25519 BBBB ci@runner'] });
  });

  it.each([
    { fp: 'SHA256:srv', want: { keyIds: [], inlineKeys: ['ssh-ed25519 BBBB ci@runner'] } },
    { fp: 'SHA256:in', want: { keyIds: ['k-srv'], inlineKeys: [] } },
    { fp: 'SHA256:cl', want: current },
  ])('withoutKey $fp', ({ fp, want }) => {
    expect(
      withoutKey(
        current,
        rows.find((r) => r.fingerprint === fp)!,
      ),
    ).toEqual(want);
  });

  it('withKey adds once', () => {
    expect(withKey(current, 'k-new').keyIds).toEqual(['k-srv', 'k-new']);
    expect(withKey(current, 'k-srv')).toBe(current);
  });
});

describe('addableKeys', () => {
  it('offers unexpired keys that are not effective yet, by name', () => {
    const rows = toManagedKeyRows(response);
    const library = [
      testKey({ id: 'z', name: 'zeta', fingerprint: 'SHA256:z' }),
      testKey({ id: 'k-srv', name: 'srv', fingerprint: 'SHA256:srv' }),
      testKey({ id: 'k-cl', name: 'cl', fingerprint: 'SHA256:cl' }),
      testKey({ id: 'x', name: 'expired', fingerprint: 'SHA256:x', expired: true }),
      testKey({ id: 'old', name: 'alpha', fingerprint: 'SHA256:old' }),
    ];
    expect(addableKeys(library, rows).map((k) => k.id)).toEqual(['old', 'z']);
  });
});

describe('toForeignKeyRows', () => {
  it('lists foreign entries read-only', () => {
    expect(toForeignKeyRows(response)).toEqual([
      { fingerprint: 'SHA256:foreign', type: 'ssh-ed25519', comment: 'ada@laptop' },
    ]);
  });
});

describe('authorized-keys-model edge cases', () => {
  it('skips missing/duplicate fingerprints and falls back to ohneName', () => {
    const rows = toManagedKeyRows(
      testKeysResponse({
        desired: [
          testDesired(testAuthorizedKey({ fingerprint: '' }), [KeySource.SERVER]),
          testDesired(serverKey, [KeySource.SERVER]),
          testDesired(serverKey, [KeySource.CLUSTER]),
          testDesired(
            testAuthorizedKey({ fingerprint: 'SHA256:noname', keyName: '', comment: '' }),
            [KeySource.INLINE],
          ),
        ],
        managed: [serverKey, serverKey],
      }),
    );
    expect(rows.map((r) => [r.fingerprint, r.name])).toEqual([
      ['SHA256:srv', 'srv'],
      ['SHA256:noname', K.ohneName],
    ]);
  });

  it('addableKeys excludes expired and active/pending keys but keeps removing keys', () => {
    const rows = toManagedKeyRows(response);
    expect(
      addableKeys(
        [
          testKey({ id: 'old', name: 'old', fingerprint: 'SHA256:old' }),
          testKey({ id: 'in', name: 'in', fingerprint: 'SHA256:in' }),
        ],
        rows,
      ).map((k) => k.id),
    ).toEqual(['old']);
  });
});
