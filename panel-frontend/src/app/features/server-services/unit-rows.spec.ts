import { UnitOperation } from '../../../gen/zenitdeck/agent/v1/services_pb';
import { formatDateTime } from '../../core/format';
import { testUnit } from './testing';
import {
  UNIT_OPERATIONS,
  availableOps,
  filterUnitRows,
  replaceUnit,
  sortUnitRows,
  toUnitRows,
  unitStateView,
  type UnitOp,
  type UnitStateFilter,
} from './unit-rows';

const NOW = new Date('2026-12-07T12:00:00Z');
const LOCALE = 'de-DE';

describe('unitStateView', () => {
  it.each([
    { active: 'active', sub: 'running', badge: 'success', text: 'Aktiv (running)' },
    { active: 'active', sub: 'active', badge: 'success', text: 'Aktiv' },
    { active: 'failed', sub: 'failed', badge: 'danger', text: 'Fehlgeschlagen' },
    { active: 'inactive', sub: 'dead', badge: 'neutral', text: 'Inaktiv (dead)' },
    { active: 'activating', sub: 'start-pre', badge: 'warning', text: 'Startet (start-pre)' },
    { active: 'weird', sub: '', badge: 'neutral', text: 'weird' },
    { active: '', sub: '', badge: 'neutral', text: '–' },
  ])('$active/$sub', ({ active, sub, badge, text }) => {
    const view = unitStateView(active, sub);
    expect(view.badge).toBe(badge);
    expect(view.text).toBe(text);
  });
});

describe('availableOps', () => {
  it.each<{ active: string; file: string; want: UnitOp[] }>([
    { active: 'active', file: 'enabled', want: ['restart', 'reload', 'stop', 'disable'] },
    { active: 'active', file: 'static', want: ['restart', 'reload', 'stop'] },
    { active: 'inactive', file: 'disabled', want: ['start', 'enable'] },
    { active: 'failed', file: 'enabled', want: ['start', 'restart', 'disable'] },
    { active: 'activating', file: 'enabled-runtime', want: ['restart', 'stop', 'disable'] },
    { active: 'inactive', file: '', want: ['start'] },
  ])('$active/$file', ({ active, file, want }) => {
    expect(availableOps({ activeState: active, unitFileState: file })).toEqual(want);
  });

  it('maps every op to its proto value', () => {
    expect(UNIT_OPERATIONS.restart).toBe(UnitOperation.RESTART);
    expect(UNIT_OPERATIONS.disable).toBe(UnitOperation.DISABLE);
  });
});

describe('toUnitRows', () => {
  it('formats a unit from ListUnits (no details)', () => {
    const [row] = toUnitRows([testUnit()], NOW, LOCALE);
    expect(row.name).toBe('nginx.service');
    expect(row.state.text).toBe('Aktiv (running)');
    expect(row.enabledText).toBe('Aktiviert');
    expect(row.memoryText).toBe('–');
    expect(row.restartsText).toBe('–');
    expect(row.restarts).toBeUndefined();
    expect(row.sinceText).toBe('vor 2 Stunden');
    expect(row.sinceTitle).toBe(formatDateTime(new Date('2026-12-07T10:00:00Z'), LOCALE));
  });

  it('formats a detailed unit from GetUnit', () => {
    const [row] = toUnitRows(
      [testUnit({ memoryBytes: 3n * 1024n * 1024n, restarts: 0, unitFileState: 'weird', since: undefined })],
      NOW,
      LOCALE,
    );
    expect(row.memoryText).toBe('3 MiB');
    expect(row.restartsText).toBe('0');
    expect(row.enabledText).toBe('weird');
    expect(row.sinceText).toBe('–');
  });
});

describe('filterUnitRows and sortUnitRows', () => {
  const rows = toUnitRows(
    [
      testUnit({ name: 'nginx.service', description: 'Web server', activeState: 'active' }),
      testUnit({ name: 'cron.service', description: 'Regular background jobs', activeState: 'failed' }),
      testUnit({ name: 'apt-daily.timer', description: 'Daily apt download', activeState: 'inactive', memoryBytes: 10n }),
      testUnit({ name: 'ssh.service', description: 'OpenBSD Secure Shell', activeState: 'activating', memoryBytes: 99n }),
    ],
    NOW,
    LOCALE,
  );
  const names = (list: { name: string }[]) => list.map((r) => r.name);

  it.each<{ filter: UnitStateFilter; search: string; want: string[] }>([
    { filter: 'all', search: '', want: ['nginx.service', 'cron.service', 'apt-daily.timer', 'ssh.service'] },
    { filter: 'active', search: '', want: ['nginx.service', 'ssh.service'] },
    { filter: 'failed', search: '', want: ['cron.service'] },
    { filter: 'inactive', search: '', want: ['apt-daily.timer'] },
    { filter: 'all', search: 'SHELL', want: ['ssh.service'] },
    { filter: 'all', search: ' apt ', want: ['apt-daily.timer'] },
    { filter: 'failed', search: 'nginx', want: [] },
  ])('filter $filter / "$search"', ({ filter, search, want }) => {
    expect(names(filterUnitRows(rows, filter, search))).toEqual(want);
  });

  it.each([
    { key: 'name', direction: 'asc' as const, want: ['apt-daily.timer', 'cron.service', 'nginx.service', 'ssh.service'] },
    { key: 'name', direction: 'desc' as const, want: ['ssh.service', 'nginx.service', 'cron.service', 'apt-daily.timer'] },
    { key: 'state', direction: 'asc' as const, want: ['cron.service', 'ssh.service', 'nginx.service', 'apt-daily.timer'] },
    // Missing memory values go last in both directions.
    { key: 'memory', direction: 'desc' as const, want: ['ssh.service', 'apt-daily.timer', 'cron.service', 'nginx.service'] },
    { key: 'memory', direction: 'asc' as const, want: ['apt-daily.timer', 'ssh.service', 'cron.service', 'nginx.service'] },
  ])('sorts by $key $direction', ({ key, direction, want }) => {
    expect(names(sortUnitRows(rows, { key, direction }))).toEqual(want);
  });

  it('keeps the order without sort or with an unknown key', () => {
    expect(names(sortUnitRows(rows, null))).toEqual(names(rows));
    expect(names(sortUnitRows(rows, { key: 'nope', direction: 'asc' }))).toEqual(names(rows));
  });
});

describe('replaceUnit', () => {
  it.each([
    { name: 'nginx.service', want: ['nginx.service', 'cron.service'], state: 'inactive' },
    { name: 'new.service', want: ['nginx.service', 'cron.service', 'new.service'], state: 'inactive' },
  ])('$name', ({ name, want, state }) => {
    const list = [testUnit(), testUnit({ name: 'cron.service' })];
    const next = replaceUnit(list, testUnit({ name, activeState: state }));
    expect(next.map((u) => u.name)).toEqual(want);
    expect(next.find((u) => u.name === name)?.activeState).toBe(state);
    expect(list[0].activeState).toBe('active');
  });
});
