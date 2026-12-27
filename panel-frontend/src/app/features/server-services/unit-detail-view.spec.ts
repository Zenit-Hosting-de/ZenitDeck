import { formatDateTime } from '../../core/format';
import { testUnit } from './testing';
import { formatCpuTime, unitDetailItems } from './unit-detail-view';

describe('formatCpuTime', () => {
  it.each([
    { nsec: 1_500_000_000n, want: '1,5 s' },
    { nsec: 1_234_000_000n, want: '1,23 s' },
    { nsec: 12_340_000_000n, want: '12,3 s' },
    { nsec: 123_000_000_000n, want: '2 min 3 s' },
    { nsec: 7_380_000_000_000n, want: '2 h 3 min' },
  ])('$nsec ns', ({ nsec, want }) => {
    expect(formatCpuTime(nsec, 'de-DE')).toBe(want);
  });
});

describe('unitDetailItems', () => {
  it('lists the status facts', () => {
    const items = unitDetailItems(
      testUnit({ memoryBytes: 2048n, cpuNsec: 1_000_000_000n, restarts: 3 }),
      new Date('2026-12-07T12:00:00Z'),
      'de-DE',
    );
    const map = Object.fromEntries(items.map((i) => [i.term, i.value]));
    expect(map).toMatchObject({
      Beschreibung: 'A high performance web server',
      Zustand: 'Aktiv',
      Unterzustand: 'running',
      Autostart: 'Aktiviert',
      'Haupt-PID': '812',
      Seit: formatDateTime(new Date('2026-12-07T10:00:00Z'), 'de-DE'),
      Speicher: '2 KiB',
      'CPU-Zeit': '1 s',
      Neustarts: '3',
    });
  });

  it('shows dashes for missing values', () => {
    const items = unitDetailItems(
      testUnit({ description: '', mainPid: 0, since: undefined, unitFileState: '' }),
      new Date(),
      'de-DE',
    );
    const map = Object.fromEntries(items.map((i) => [i.term, i.value]));
    expect(map).toMatchObject({ Beschreibung: '–', 'Haupt-PID': '–', Seit: '–', Speicher: '–', 'CPU-Zeit': '–' });
  });
});
