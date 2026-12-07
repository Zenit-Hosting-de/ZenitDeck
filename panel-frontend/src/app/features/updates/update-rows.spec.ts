import { create } from '@bufbuild/protobuf';
import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { UpgradeStatus, UpgradeSummarySchema } from '../../../gen/zenitdeck/api/v1/updates_pb';
import {
  filterUpdateRows,
  fromLocalInputValue,
  lastUpgradeItems,
  pruneSelection,
  refreshedText,
  scheduleError,
  selectAllState,
  severityStatus,
  sortUpdateRows,
  toLocalInputValue,
  toUpdateRows,
  upgradeStatusView,
} from './update-rows';
import { testServerUpdates, testUpdate } from './testing';
import { TEXTE } from '../../i18n/texte';

const LOCALE = 'de-DE';

describe('severityStatus', () => {
  it.each([
    ['Critical', 'danger'],
    ['important', 'danger'],
    [' HIGH ', 'danger'],
    ['moderate', 'warning'],
    ['Medium', 'warning'],
    ['low', 'info'],
    ['negligible', 'neutral'],
    ['', 'neutral'],
    ['whatever', 'neutral'],
  ])('%s -> %s', (severity, want) => {
    expect(severityStatus(severity)).toBe(want);
  });
});

describe('toUpdateRows', () => {
  it('formats versions and keeps security information', () => {
    const [row] = toUpdateRows([testUpdate()]);
    expect(row).toMatchObject({
      key: 'openssl',
      installName: 'openssl',
      versionText: '3.0.11-1 → 3.0.13-1',
      versionLabel: 'von 3.0.11-1 auf 3.0.13-1',
      origin: 'bookworm-security',
      security: true,
      severityStatus: 'danger',
    });
  });

  it('qualifies names that occur for several architectures', () => {
    const rows = toUpdateRows([
      testUpdate({ name: 'libc6', arch: 'amd64' }),
      testUpdate({ name: 'libc6', arch: 'i386' }),
      testUpdate({ name: 'curl', arch: 'amd64' }),
    ]);
    expect(rows.map((r) => r.installName)).toEqual(['libc6:amd64', 'libc6:i386', 'curl']);
  });

  it('shows a dash for missing versions', () => {
    const [row] = toUpdateRows([testUpdate({ currentVersion: '', newVersion: '2.0' })]);
    expect(row.versionText).toBe('– → 2.0');
  });
});

describe('filter and sort', () => {
  const rows = toUpdateRows(testServerUpdates().updates);

  it.each([
    {
      name: 'all',
      filter: 'all' as const,
      search: '',
      want: ['openssl', 'curl', 'linux-image-amd64'],
    },
    {
      name: 'security',
      filter: 'security' as const,
      search: '',
      want: ['openssl', 'linux-image-amd64'],
    },
    { name: 'search name', filter: 'all' as const, search: 'CURL', want: ['curl'] },
    {
      name: 'search origin',
      filter: 'all' as const,
      search: 'security',
      want: ['openssl', 'linux-image-amd64'],
    },
    { name: 'no match', filter: 'security' as const, search: 'curl', want: [] },
  ])('filters $name', ({ filter, search, want }) => {
    expect(filterUpdateRows(rows, filter, search).map((r) => r.key)).toEqual(want);
  });

  it.each([
    { name: 'default', sort: null, want: ['linux-image-amd64', 'openssl', 'curl'] },
    {
      name: 'name asc',
      sort: { key: 'name', direction: 'asc' as const },
      want: ['curl', 'linux-image-amd64', 'openssl'],
    },
    {
      name: 'name desc',
      sort: { key: 'name', direction: 'desc' as const },
      want: ['openssl', 'linux-image-amd64', 'curl'],
    },
    {
      name: 'origin asc',
      sort: { key: 'origin', direction: 'asc' as const },
      want: ['curl', 'linux-image-amd64', 'openssl'],
    },
    {
      name: 'security desc',
      sort: { key: 'security', direction: 'desc' as const },
      want: ['linux-image-amd64', 'openssl', 'curl'],
    },
  ])('sorts $name', ({ sort, want }) => {
    expect(sortUpdateRows(rows, sort).map((r) => r.key)).toEqual(want);
  });
});

describe('selection helpers', () => {
  const rows = toUpdateRows(testServerUpdates().updates);

  it('prunes vanished keys', () => {
    expect([...pruneSelection(new Set(['curl', 'gone']), rows)]).toEqual(['curl']);
  });

  it.each([
    { name: 'none', selected: [], want: { checked: false, indeterminate: false } },
    { name: 'some', selected: ['curl'], want: { checked: false, indeterminate: true } },
    {
      name: 'all',
      selected: ['curl', 'openssl', 'linux-image-amd64'],
      want: { checked: true, indeterminate: false },
    },
  ])('select all state: $name', ({ selected, want }) => {
    expect(selectAllState(new Set(selected), rows)).toEqual(want);
  });

  it('is unchecked for an empty table', () => {
    expect(selectAllState(new Set(), [])).toEqual({ checked: false, indeterminate: false });
  });
});

describe('refreshedText', () => {
  it('names time and distance', () => {
    const text = refreshedText(testServerUpdates(), new Date('2026-12-07T12:00:00Z'), LOCALE);
    expect(text).toMatch(/^Stand: 07\.12\.2026, \d\d:55 \(vor 5 Minuten\)$/);
  });

  it('asks for a refresh when never refreshed', () => {
    expect(refreshedText(testServerUpdates({ refreshedAt: undefined }), new Date(), LOCALE)).toBe(
      TEXTE.updates.nieAktualisiert,
    );
    expect(refreshedText(undefined, new Date(), LOCALE)).toBe(TEXTE.updates.nieAktualisiert);
  });
});

describe('last upgrade', () => {
  it.each([
    [UpgradeStatus.SUCCEEDED, 'success'],
    [UpgradeStatus.FAILED, 'danger'],
    [UpgradeStatus.CANCELED, 'warning'],
    [UpgradeStatus.UNSPECIFIED, 'neutral'],
  ])('status %s -> %s', (status, badge) => {
    expect(upgradeStatusView(status).badge).toBe(badge);
  });

  it('lists the facts', () => {
    const summary = create(UpgradeSummarySchema, {
      jobId: 'j',
      status: UpgradeStatus.FAILED,
      startedAt: timestampFromDate(new Date('2026-12-07T10:00:00Z')),
      finishedAt: timestampFromDate(new Date('2026-12-07T10:05:00Z')),
      upgradedCount: 2,
      upgraded: ['openssl', 'curl'],
      failed: ['nginx'],
      rebootRequired: true,
      requestedBy: 'ada',
      error: 'dpkg failed',
    });
    const items = lastUpgradeItems(summary, LOCALE);
    const L = TEXTE.updates.letzteInstallation;
    expect(items.map((i) => i.term)).toEqual([
      L.gestartet,
      L.beendet,
      L.pakete,
      L.fehlgeschlagen,
      L.neustart,
      L.angefordert,
      L.fehler,
    ]);
    expect(items.find((i) => i.term === L.pakete)).toMatchObject({
      value: '2',
      note: 'openssl, curl',
    });
    expect(items.find((i) => i.term === L.neustart)?.value).toBe(L.neustartOffen);
  });
});

describe('local date input', () => {
  it('round-trips a local time', () => {
    const date = new Date(2026, 11, 24, 18, 5);
    expect(toLocalInputValue(date)).toBe('2026-12-24T18:05');
    expect(fromLocalInputValue('2026-12-24T18:05')?.getTime()).toBe(date.getTime());
  });

  it.each(['', 'gestern', '2026-02-31T10:00', '2026-12-24 18:05'])('rejects %j', (value) => {
    expect(fromLocalInputValue(value)).toBeUndefined();
  });
});

describe('scheduleError', () => {
  const now = new Date(2026, 11, 7, 12, 0);
  const limits = { minLeadMinutes: 1, maxAheadDays: 90 };
  const D = TEXTE.updates.installDialog;

  it.each([
    { name: 'empty', value: '', want: D.startzeitFehlt },
    { name: 'invalid', value: 'morgen', want: D.startzeitFehlt },
    { name: 'past', value: '2026-12-07T11:00', want: D.startzeitVergangen(1) },
    { name: 'too soon', value: '2026-12-07T12:00', want: D.startzeitVergangen(1) },
    { name: 'too far', value: '2027-06-01T12:00', want: D.startzeitZuWeit(90) },
    { name: 'valid', value: '2026-12-08T03:00', want: undefined },
  ])('$name', ({ value, want }) => {
    expect(scheduleError(value, now, limits)).toBe(want);
  });
});
