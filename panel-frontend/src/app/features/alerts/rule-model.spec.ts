import { create } from '@bufbuild/protobuf';
import {
  AlertMetric,
  AlertOperator,
  AlertRuleSchema,
  AlertSeverity,
} from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { DEFAULT_ALERTS_SETTINGS } from './alerts-settings';
import {
  channelNames,
  conditionSummary,
  emptyRuleForm,
  formToRule,
  parseDecimal,
  parseWhole,
  ruleToForm,
  scopeSummary,
  splitList,
  type RuleFormModel,
} from './rule-model';
import { testRule, testSmtpChannel } from './testing';

const S = DEFAULT_ALERTS_SETTINGS.rules;

function model(overrides: Partial<RuleFormModel>): RuleFormModel {
  return { ...emptyRuleForm(S), name: 'Regel', ...overrides };
}

describe('formToRule', () => {
  it.each<[string, Partial<RuleFormModel>, unknown]>([
    [
      'cpu',
      { type: 'cpu', operator: 'gte', threshold: '92,5', forSeconds: '120' },
      {
        case: 'metric',
        value: {
          metric: AlertMetric.CPU,
          operator: AlertOperator.GTE,
          threshold: 92.5,
          mountpoint: '',
          forSeconds: 120,
        },
      },
    ],
    [
      'disk with mountpoint',
      { type: 'disk', threshold: '90', mountpoint: ' /var ', forSeconds: '0' },
      {
        case: 'metric',
        value: {
          metric: AlertMetric.DISK_USED_PERCENT,
          operator: AlertOperator.GT,
          threshold: 90,
          mountpoint: '/var',
          forSeconds: 0,
        },
      },
    ],
    [
      'mountpoint ignored for cpu',
      { type: 'cpu', threshold: '90', mountpoint: '/var' },
      { case: 'metric', value: expect.objectContaining({ mountpoint: '' }) },
    ],
    [
      'offline',
      { type: 'offline', forSeconds: '180' },
      { case: 'serverOffline', value: { forSeconds: 180 } },
    ],
    [
      'unit failed',
      {
        type: 'unitFailed',
        unitPatterns: 'nginx.service, *.timer nginx.service',
        autoResolveSeconds: '0',
      },
      {
        case: 'unitFailed',
        value: { unitPatterns: ['nginx.service', '*.timer'], autoResolveSeconds: 0 },
      },
    ],
    [
      'agent event',
      { type: 'agentEvent', eventKind: ' metrics_dropped ', autoResolveSeconds: '600' },
      { case: 'agentEvent', value: { kind: 'metrics_dropped', autoResolveSeconds: 600 } },
    ],
  ])('%s', (_name, overrides, condition) => {
    const rule = formToRule(model(overrides), '');
    expect(rule.condition).toEqual({ kind: condition });
  });

  it.each<[string, Partial<RuleFormModel>, unknown]>([
    ['all servers', { scopeKind: 'all', serverIds: ['x'] }, { case: 'allServers', value: true }],
    [
      'server ids',
      { scopeKind: 'servers', serverIds: ['s1', 's2'] },
      { case: 'serverIds', value: { ids: ['s1', 's2'] } },
    ],
    [
      'labels',
      {
        scopeKind: 'labels',
        labels: [
          { key: ' env ', value: 'prod ' },
          { key: '', value: '' },
        ],
      },
      { case: 'labels', value: { match: { env: 'prod' } } },
    ],
  ])('scope %s', (_name, overrides, selector) => {
    expect(formToRule(model(overrides), '').scope).toEqual({ selector });
  });

  it('maps the notification fields', () => {
    const rule = formToRule(
      model({
        name: ' CPU ',
        severity: 'critical',
        channelIds: ['c1'],
        repeatSeconds: '0',
        sendResolved: false,
        enabled: false,
      }),
      'r1',
    );
    expect(rule).toMatchObject({
      id: 'r1',
      name: 'CPU',
      severity: AlertSeverity.CRITICAL,
      channelIds: ['c1'],
      repeatIntervalSeconds: 0,
      sendResolved: false,
      enabled: false,
    });
  });
});

describe('ruleToForm', () => {
  it('round-trips a rule through the form', () => {
    const rule = testRule({
      scope: { selector: { case: 'labels', value: { match: { env: 'prod', role: 'db' } } } },
    });
    const form = ruleToForm(rule, S);
    expect(form).toMatchObject({
      type: 'cpu',
      operator: 'gt',
      threshold: '90',
      forSeconds: '300',
      scopeKind: 'labels',
    });
    const back = create(AlertRuleSchema, formToRule(form, rule.id));
    expect(back.condition).toEqual(rule.condition);
    expect(back.scope).toEqual(rule.scope);
    expect(back.channelIds).toEqual(rule.channelIds);
  });
});

describe('conditionSummary', () => {
  it.each([
    ['cpu', testRule().condition, 'CPU > 90 % für 5 min'],
    [
      'disk all mounts',
      create(AlertRuleSchema, {
        condition: {
          kind: {
            case: 'metric',
            value: {
              metric: AlertMetric.DISK_USED_PERCENT,
              operator: AlertOperator.GTE,
              threshold: 95,
            },
          },
        },
      }).condition,
      'Disk alle ≥ 95 %',
    ],
    [
      'offline',
      create(AlertRuleSchema, {
        condition: { kind: { case: 'serverOffline', value: { forSeconds: 180 } } },
      }).condition,
      'Offline für 3 min',
    ],
    [
      'unit failed',
      create(AlertRuleSchema, {
        condition: { kind: { case: 'unitFailed', value: { unitPatterns: ['nginx.service'] } } },
      }).condition,
      'Unit fehlgeschlagen: nginx.service',
    ],
    ['none', undefined, 'Unbekannte Bedingung'],
  ])('%s', (_name, condition, text) => {
    expect(conditionSummary(condition, 'de-DE')).toBe(text);
  });
});

describe('scopeSummary', () => {
  const names = new Map([
    ['s1', 'web-01'],
    ['s2', 'db-01'],
  ]);
  it.each([
    ['all', testRule().scope, 'Alle Server'],
    [
      'ids',
      create(AlertRuleSchema, {
        scope: { selector: { case: 'serverIds', value: { ids: ['s1', 's2'] } } },
      }).scope,
      'web-01, db-01',
    ],
    [
      'many ids',
      create(AlertRuleSchema, {
        scope: { selector: { case: 'serverIds', value: { ids: ['a', 'b', 'c', 'd'] } } },
      }).scope,
      '4 Server',
    ],
    [
      'labels',
      create(AlertRuleSchema, {
        scope: { selector: { case: 'labels', value: { match: { role: 'db', env: 'prod' } } } },
      }).scope,
      'Labels env=prod, role=db',
    ],
  ])('%s', (_name, scope, text) => {
    expect(scopeSummary(scope, names)).toBe(text);
  });
});

describe('helpers', () => {
  it.each([
    ['90', 90],
    ['92,5', 92.5],
    ['1.25', 1.25],
    ['abc', Number.NaN],
    ['', Number.NaN],
    ['1e3', Number.NaN],
  ])('parseDecimal(%j)', (text, n) => {
    expect(parseDecimal(text)).toBe(n);
  });

  it.each([
    ['0', 0],
    ['300', 300],
    ['-1', Number.NaN],
    ['1.5', Number.NaN],
  ])('parseWhole(%j)', (text, n) => {
    expect(parseWhole(text)).toBe(n);
  });

  it('splits lists', () => {
    expect(splitList(' a, b\nc;a ')).toEqual(['a', 'b', 'c']);
  });

  it('names channels', () => {
    expect(channelNames([], [])).toBe('Keine');
    expect(channelNames(['ch-mail', 'gone'], [testSmtpChannel()])).toBe('Ops-Mail, gone');
  });
});
