import {
  AlertEventType,
  AlertMetric,
  AlertSeverity,
  AlertState,
} from '../../../gen/zenitdeck/api/v1/alerts_pb';
import {
  EMPTY_LISTS,
  applyEvent,
  criticalCount,
  formatMetricValue,
  listsFromSnapshot,
  matchingSilence,
  rulesById,
  severityView,
  toAlertRows,
  upsertAlert,
  type AlertLists,
} from './alert-model';
import { T0, at, testAlert, testEvent, testRule, testSilence } from './testing';

const ids = (lists: AlertLists) => ({
  open: lists.open.map((a) => a.id),
  resolved: lists.resolved.map((a) => a.id),
});

describe('severityView', () => {
  it.each([
    [AlertSeverity.CRITICAL, 'danger', 'Kritisch'],
    [AlertSeverity.WARNING, 'warning', 'Warnung'],
    [AlertSeverity.INFO, 'info', 'Info'],
    [AlertSeverity.UNSPECIFIED, 'neutral', 'Unbekannt'],
  ])('maps %s to %s', (severity, badge, text) => {
    expect(severityView(severity)).toMatchObject({ badge, text });
  });
});

describe('listsFromSnapshot', () => {
  it('sorts open alerts by severity, then newest first, and drops other states', () => {
    const lists = listsFromSnapshot(
      [
        testAlert({ id: 'warn', severity: AlertSeverity.WARNING, firingAt: at(-1) }),
        testAlert({ id: 'crit-old', firingAt: at(-30) }),
        testAlert({ id: 'crit-new', firingAt: at(-2) }),
        testAlert({ id: 'pending', state: AlertState.PENDING }),
      ],
      [
        testAlert({ id: 'r1', state: AlertState.RESOLVED, resolvedAt: at(-50) }),
        testAlert({ id: 'r2', state: AlertState.RESOLVED, resolvedAt: at(-5) }),
        testAlert({ id: 'r3', state: AlertState.RESOLVED, resolvedAt: at(-20) }),
      ],
      2,
    );
    expect(ids(lists)).toEqual({ open: ['crit-new', 'crit-old', 'warn'], resolved: ['r2', 'r3'] });
  });
});

describe('applyEvent', () => {
  const base: AlertLists = {
    open: [testAlert({ id: 'a1' }), testAlert({ id: 'a2', severity: AlertSeverity.WARNING })],
    resolved: [testAlert({ id: 'old', state: AlertState.RESOLVED, resolvedAt: at(-60) })],
  };
  const resolvedA1 = testAlert({ id: 'a1', state: AlertState.RESOLVED, resolvedAt: at(1) });
  const acked = testAlert({ id: 'a2', severity: AlertSeverity.WARNING, acknowledgedBy: 'ada' });

  it.each([
    [
      'firing adds a new alert',
      AlertEventType.FIRING,
      testAlert({ id: 'a3', severity: AlertSeverity.INFO }),
      { open: ['a1', 'a2', 'a3'], resolved: ['old'] },
    ],
    [
      'firing again replaces, no duplicate',
      AlertEventType.FIRING,
      testAlert({ id: 'a1', value: 99 }),
      { open: ['a1', 'a2'], resolved: ['old'] },
    ],
    [
      'resolved moves to the resolved list',
      AlertEventType.RESOLVED,
      resolvedA1,
      { open: ['a2'], resolved: ['a1', 'old'] },
    ],
    [
      'cleared drops a pending alert',
      AlertEventType.CLEARED,
      testAlert({ id: 'a2' }),
      { open: ['a1'], resolved: ['old'] },
    ],
    [
      'pending is ignored',
      AlertEventType.PENDING,
      testAlert({ id: 'p', state: AlertState.PENDING }),
      { open: ['a1', 'a2'], resolved: ['old'] },
    ],
    [
      'acknowledged updates in place',
      AlertEventType.ACKNOWLEDGED,
      acked,
      { open: ['a1', 'a2'], resolved: ['old'] },
    ],
  ])('%s', (_name, type, alert, expected) => {
    const next = applyEvent(base, testEvent(type, alert), 10);
    expect(ids(next)).toEqual(expected);
  });

  it('keeps the acknowledged data', () => {
    const next = applyEvent(base, testEvent(AlertEventType.ACKNOWLEDGED, acked), 10);
    expect(next.open.find((a) => a.id === 'a2')?.acknowledgedBy).toBe('ada');
  });

  it('caps the resolved list', () => {
    const next = applyEvent(base, testEvent(AlertEventType.RESOLVED, resolvedA1), 1);
    expect(ids(next).resolved).toEqual(['a1']);
  });

  it('returns the same lists for an event without alert', () => {
    const event = testEvent(AlertEventType.FIRING, testAlert());
    event.alert = undefined;
    expect(applyEvent(base, event, 10)).toBe(base);
  });
});

describe('upsertAlert', () => {
  it('replaces an open alert and adds an unknown one', () => {
    let lists = upsertAlert(EMPTY_LISTS, testAlert({ id: 'x' }), 5);
    lists = upsertAlert(lists, testAlert({ id: 'x', acknowledgedBy: 'bob' }), 5);
    expect(lists.open).toHaveLength(1);
    expect(lists.open[0]?.acknowledgedBy).toBe('bob');
  });
});

describe('criticalCount', () => {
  it('counts firing critical alerts only', () => {
    expect(
      criticalCount([
        testAlert({ id: '1' }),
        testAlert({ id: '2', severity: AlertSeverity.WARNING }),
        testAlert({ id: '3', state: AlertState.PENDING }),
        testAlert({ id: '4' }),
      ]),
    ).toBe(2);
  });
});

describe('matchingSilence', () => {
  const alert = testAlert();
  it.each([
    ['rule and server match', testSilence(), 's1'],
    ['server-wide silence', testSilence({ ruleId: '' }), 's1'],
    ['rule-wide silence', testSilence({ serverId: '' }), 's1'],
    ['other server', testSilence({ serverId: 'srv-2' }), undefined],
    ['other rule', testSilence({ ruleId: 'r-x' }), undefined],
    ['expired', testSilence({ endsAt: at(-1) }), undefined],
    ['started after the reference time (clock skew)', testSilence({ startsAt: at(5) }), 's1'],
    ['empty selector', testSilence({ ruleId: '', serverId: '' }), undefined],
  ])('%s', (_name, silence, expected) => {
    expect(matchingSilence(alert, [silence], T0)?.id).toBe(expected);
  });

  it('prefers the silence that ends last', () => {
    const found = matchingSilence(
      alert,
      [testSilence({ id: 'short', endsAt: at(10) }), testSilence({ id: 'long', endsAt: at(120) })],
      T0,
    );
    expect(found?.id).toBe('long');
  });
});

describe('formatMetricValue', () => {
  it.each([
    [AlertMetric.CPU, 97.54, '97,5\u00a0%'],
    [AlertMetric.DISK_USED_PERCENT, 91, '91\u00a0%'],
    [AlertMetric.LOAD1_PER_CPU, 1.5, '1,50'],
    [AlertMetric.NET_RX, 1048576, '1\u00a0MiB/s'],
    [AlertMetric.UNSPECIFIED, 1234.567, '1.234,57'],
  ])('%s %s', (metric, value, text) => {
    expect(formatMetricValue(value, metric, 'de-DE')).toBe(text);
  });
});

describe('toAlertRows', () => {
  const ctx = {
    rules: rulesById([testRule()]),
    silences: [testSilence()],
    now: T0,
    locale: 'de-DE',
  };

  it('formats value, time, acknowledgement and silence', () => {
    const [row] = toAlertRows(
      [
        testAlert({
          acknowledgedBy: 'ada',
          acknowledgedAt: at(-1),
          details: { mountpoint: '/var' },
        }),
      ],
      ctx,
      false,
    );
    expect(row).toMatchObject({
      serverName: 'web-01',
      ruleName: 'CPU hoch',
      value: '97,5\u00a0%',
      since: 'vor 5 Minuten',
      details: 'mountpoint /var',
      maintenance: false,
    });
    expect(row?.acknowledged).toContain('Bestätigt von ada');
    expect(row?.silencedUntil).toContain('Stumm bis');
  });

  it('marks a suppressed alert without silence as maintenance', () => {
    const [row] = toAlertRows([testAlert({ suppressed: true, serverId: 'srv-2' })], ctx, false);
    expect(row?.maintenance).toBe(true);
    expect(row?.silencedUntil).toBe('');
  });

  it('shows "–" as value for non-metric rules and the resolution time for resolved alerts', () => {
    const [row] = toAlertRows(
      [testAlert({ ruleId: 'unknown', state: AlertState.RESOLVED, resolvedAt: at(-60) })],
      ctx,
      true,
    );
    expect(row?.value).toBe('–');
    expect(row?.since).toBe('vor 1 Stunde');
  });
});
