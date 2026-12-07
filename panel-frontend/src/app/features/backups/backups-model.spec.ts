import { BackupDatabaseType, BackupRunStatus } from '../../../gen/zenitdeck/api/v1/backups_pb';
import {
  commaList,
  defaultRestorePath,
  effectiveLabel,
  isValidCron,
  isValidPattern,
  isValidTargetPath,
  newSourceRow,
  parseMapping,
  presetKey,
  retentionError,
  rowsToSpecs,
  runStatusView,
  sourceRowError,
  sourcesError,
  type SourceRow,
} from './backups-model';
import { DEFAULT_BACKUPS_SETTINGS as S } from './backups-settings';
import { TEXTE } from '../../i18n/texte';

function dir(path: string, extra: Partial<SourceRow> = {}): SourceRow {
  return { ...newSourceRow('directory'), path, ...extra };
}

function db(name: string, extra: Partial<SourceRow> = {}): SourceRow {
  return { ...newSourceRow('database'), dbName: name, ...extra };
}

describe('backups-model', () => {
  describe('isValidCron', () => {
    const cases: [string, boolean][] = [
      ['', true],
      ['@daily', true],
      ['0 3 * * *', true],
      ['*/15 * * * *', true],
      ['0 2 * * mon-fri', true],
      ['0 4 1,15 jan-jun *', true],
      ['0 3 * *', false],
      ['60 3 * * *', false],
      ['0 24 * * *', false],
      ['*/0 * * * *', false],
      ['0 3 * * * *', false],
      ['5-1 * * * *', false],
      ['0 3 * * xyz', false],
      ['; rm -rf / * * * *', false],
    ];
    for (const [expr, ok] of cases) {
      it(`"${expr}" -> ${ok}`, () => expect(isValidCron(expr)).toBe(ok));
    }
  });

  it('presetKey maps presets and custom expressions', () => {
    const first = S.schedulePresets[0];
    expect(presetKey(first.cron, S.schedulePresets)).toBe(first.key);
    expect(presetKey('7 7 7 7 *', S.schedulePresets)).toBe('eigen');
  });

  describe('path and pattern validation (traversal)', () => {
    const paths: [string, boolean][] = [
      ['/srv/app', true],
      ['/', false],
      ['srv/app', false],
      ['/srv/../etc', false],
      ['/srv/./app', false],
      ['/srv//app', false],
      ['/srv/app/', false],
      ['/srv/a,b', false],
      ['/srv/\napp', false],
    ];
    for (const [p, ok] of paths) {
      it(`target path ${JSON.stringify(p)} -> ${ok}`, () => expect(isValidTargetPath(p)).toBe(ok));
    }
    const patterns: [string, boolean][] = [
      ['*.log', true],
      ['cache/*', true],
      ['', false],
      ['/abs', false],
      ['../up', false],
      ['a/**/b', false],
    ];
    for (const [p, ok] of patterns) {
      it(`pattern ${JSON.stringify(p)} -> ${ok}`, () => expect(isValidPattern(p)).toBe(ok));
    }
  });

  describe('sourceRowError', () => {
    const E = TEXTE.backups.editor.ungueltig;
    const cases: [string, SourceRow, string][] = [
      ['valid directory', dir('/srv/app', { include: '*.php\n\n*.ini' }), ''],
      ['relative directory', dir('srv/app'), E.pfad],
      ['traversal directory', dir('/srv/../etc'), E.pfad],
      ['bad mask', dir('/srv/app', { exclude: '../secret' }), E.maske('../secret')],
      ['valid database', db('app', { host: 'db.internal', port: '5432', username: 'backup' }), ''],
      ['bad database name', db('app; drop', { label: 'db-app' }), E.datenbank],
      ['bad host', db('app', { host: '-x' }), E.host],
      ['bad port', db('app', { port: '70000' }), E.port],
    ];
    for (const [name, row, want] of cases) {
      it(name, () => expect(sourceRowError(row, S)).toBe(want));
    }
  });

  it('sourcesError requires sources and unique labels', () => {
    expect(sourcesError([], S)).toBe(TEXTE.backups.editor.ungueltig.quellen);
    expect(sourcesError([dir('/srv/a'), dir('/srv/a')], S)).toBe(
      TEXTE.backups.editor.ungueltig.bezeichnung,
    );
    expect(sourcesError([dir('/srv/a'), db('app')], S)).toBe('');
  });

  it('rowsToSpecs builds oneof sources with default labels', () => {
    const specs = rowsToSpecs([
      dir('/srv/app', { include: 'a\n b ', exclude: '' }),
      db('shop', { dbType: 'mysql', port: '3306', password: 'pw' }),
    ]);
    expect(specs[0]).toEqual({
      label: 'dir:/srv/app',
      source: { case: 'directory', value: { path: '/srv/app', include: ['a', 'b'], exclude: [] } },
    });
    expect(specs[1].label).toBe('mysql:shop');
    expect(specs[1].source).toEqual({
      case: 'database',
      value: {
        type: BackupDatabaseType.MYSQL,
        name: 'shop',
        host: '',
        port: 3306,
        username: '',
        password: 'pw',
      },
    });
    expect(effectiveLabel(db('x', { label: ' custom ' }))).toBe('custom');
  });

  it('retentionError checks bounds', () => {
    const r = S.defaultRetention;
    expect(retentionError(r, 100)).toBe('');
    expect(retentionError({ ...r, keepLast: -1 }, 100)).not.toBe('');
    expect(retentionError({ ...r, keepDaily: 101 }, 100)).not.toBe('');
  });

  it('runStatusView maps statuses to badges', () => {
    expect(runStatusView(BackupRunStatus.FAILED).badge).toBe('danger');
    expect(runStatusView(BackupRunStatus.SUCCEEDED).badge).toBe('success');
  });

  it('defaultRestorePath uses the snapshot prefix', () => {
    expect(
      defaultRestorePath('/var/restore/', 'web', '0193c6a0-1111-7000-8000-000000000000'),
    ).toMatch(/^\/var\/restore\/web-0193c6a0/);
  });

  it('commaList and parseMapping', () => {
    expect(commaList(' a, ,b ,')).toEqual(['a', 'b']);
    expect(parseMapping('')).toEqual({});
    expect(parseMapping('prod=restore, web = web2')).toEqual({ prod: 'restore', web: 'web2' });
    expect(parseMapping('prod')).toBeUndefined();
    expect(parseMapping('a=b=c')).toBeUndefined();
  });
});
