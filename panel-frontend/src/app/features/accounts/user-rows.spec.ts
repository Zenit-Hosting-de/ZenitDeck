import { SudoMode } from '../../../gen/zenitdeck/api/v1/accounts_pb';
import { testUser } from './testing';
import {
  commentError,
  filterUserRows,
  groupChanges,
  sortUserRows,
  sudoToValue,
  sudoView,
  toUserRows,
  uidError,
  valueToSudo,
} from './user-rows';
import { TEXTE } from '../../i18n/texte';

const V = TEXTE.accounts.validierung;

describe('toUserRows', () => {
  it('maps users with group text, sudo view and key count', () => {
    const [row] = toUserRows([testUser({ groups: ['docker', 'adm'], sudo: SudoMode.NOPASSWD })]);
    expect(row.groupsText).toBe('docker, adm');
    expect(row.sudoText).toBe(TEXTE.accounts.sudo.nopasswd);
    expect(row.sudoStatus).toBe('danger');
    expect(row.keyCount).toBe(1);
  });

  it('shows a dash without supplementary groups', () => {
    expect(toUserRows([testUser({ groups: [] })])[0].groupsText).toBe('–');
  });
});

describe('sudoView', () => {
  it.each([
    { mode: SudoMode.UNSPECIFIED, text: TEXTE.accounts.sudo.none, status: 'neutral' },
    { mode: SudoMode.NONE, text: TEXTE.accounts.sudo.none, status: 'neutral' },
    { mode: SudoMode.PASSWORD, text: TEXTE.accounts.sudo.password, status: 'warning' },
    { mode: SudoMode.NOPASSWD, text: TEXTE.accounts.sudo.nopasswd, status: 'danger' },
  ])('$mode', ({ mode, text, status }) => {
    expect(sudoView(mode)).toEqual({ text, status });
  });
});

describe('sudo value mapping', () => {
  it.each([
    { mode: SudoMode.NONE, value: 'none' },
    { mode: SudoMode.PASSWORD, value: 'password' },
    { mode: SudoMode.NOPASSWD, value: 'nopasswd' },
  ] as const)('$value round-trips', ({ mode, value }) => {
    expect(sudoToValue(mode)).toBe(value);
    expect(valueToSudo(value)).toBe(mode);
  });
});

describe('filterUserRows and sortUserRows', () => {
  const rows = toUserRows([
    testUser({ name: 'deploy', uid: 1001, groups: ['docker'], comment: 'CI' }),
    testUser({
      name: 'ada',
      uid: 1000,
      groups: ['sudo'],
      comment: 'Ada Lovelace',
      managedKeyCount: 3,
    }),
    testUser({ name: 'backup', uid: 1002, groups: [], comment: '', sudo: SudoMode.PASSWORD }),
  ]);
  const names = (r: { name: string }[]) => r.map((x) => x.name);

  it.each([
    { search: '', want: ['deploy', 'ada', 'backup'] },
    { search: 'ADA', want: ['ada'] },
    { search: 'docker', want: ['deploy'] },
    { search: 'lovelace', want: ['ada'] },
    { search: 'nobody', want: [] },
  ])('filter "$search"', ({ search, want }) => {
    expect(names(filterUserRows(rows, search))).toEqual(want);
  });

  it.each([
    { sort: null, want: ['ada', 'deploy', 'backup'] },
    { sort: { key: 'name', direction: 'asc' as const }, want: ['ada', 'backup', 'deploy'] },
    { sort: { key: 'uid', direction: 'desc' as const }, want: ['backup', 'deploy', 'ada'] },
    { sort: { key: 'keys', direction: 'desc' as const }, want: ['ada', 'backup', 'deploy'] },
    { sort: { key: 'sudo', direction: 'desc' as const }, want: ['backup', 'ada', 'deploy'] },
  ])('sort $sort', ({ sort, want }) => {
    expect(names(sortUserRows(rows, sort))).toEqual(want);
  });
});

describe('groupChanges', () => {
  it.each([
    { current: ['a', 'b'], wanted: ['a', 'b'], add: [], remove: [] },
    { current: ['a'], wanted: ['a', 'c', 'b'], add: ['b', 'c'], remove: [] },
    { current: ['a', 'b'], wanted: [], add: [], remove: ['a', 'b'] },
    { current: ['a', 'b'], wanted: ['b', 'c'], add: ['c'], remove: ['a'] },
  ])('$current -> $wanted', ({ current, wanted, add, remove }) => {
    expect(groupChanges(current, wanted)).toEqual({ add, remove });
  });
});

describe('commentError', () => {
  it.each([
    { comment: '', want: '' },
    { comment: 'Ada Lovelace', want: '' },
    { comment: 'Jürgen Müller', want: '' },
    { comment: 'a:b', want: V.kommentarZeichen },
    { comment: 'tab\there', want: V.kommentarZeichen },
    { comment: ' padded', want: V.kommentarLeerzeichen },
    { comment: 'x'.repeat(129), want: V.kommentarZuLang(128) },
    { comment: 'ü'.repeat(65), want: V.kommentarZuLang(128) },
  ])('"$comment"', ({ comment, want }) => {
    expect(commentError(comment, 128)).toBe(want);
  });
});

describe('uidError', () => {
  it.each([
    { value: '', want: '' },
    { value: '1500', want: '' },
    { value: ' 1000 ', want: '' },
    { value: '-1', want: V.uidZahl },
    { value: '12a', want: V.uidZahl },
    { value: '999', want: V.uidBereich(1000, 60000) },
    { value: '60001', want: V.uidBereich(1000, 60000) },
  ])('"$value"', ({ value, want }) => {
    expect(uidError(value, 1000, 60000)).toBe(want);
  });
});
