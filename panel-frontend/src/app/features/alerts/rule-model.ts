import {
  AlertMetric,
  AlertOperator,
  AlertSeverity,
  type AlertChannel,
  type AlertCondition,
  type AlertRule,
  type AlertScope,
} from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { formatDuration } from '../../core/format';
import { labelsToRows, rowsToLabels, type LabelRow } from '../../shared/label-editor/labels';
import { formatMetricValue } from './alert-model';
import type { RuleInit } from './alerts-api';
import type { AlertRuleSettings } from './alerts-settings';
import { TEXTE } from '../../i18n/texte';

/** Condition types of the rule dialog; the metric ones map to {@link AlertMetric}. */
export type ConditionType =
  | 'cpu'
  | 'mem'
  | 'disk'
  | 'load'
  | 'swap'
  | 'netRx'
  | 'netTx'
  | 'offline'
  | 'unitFailed'
  | 'agentEvent';

export const CONDITION_TYPES: readonly ConditionType[] = [
  'cpu',
  'mem',
  'disk',
  'load',
  'swap',
  'netRx',
  'netTx',
  'offline',
  'unitFailed',
  'agentEvent',
];

const METRIC_OF: Readonly<Partial<Record<ConditionType, AlertMetric>>> = {
  cpu: AlertMetric.CPU,
  mem: AlertMetric.MEM_USED_PERCENT,
  disk: AlertMetric.DISK_USED_PERCENT,
  load: AlertMetric.LOAD1_PER_CPU,
  swap: AlertMetric.SWAP_USED_PERCENT,
  netRx: AlertMetric.NET_RX,
  netTx: AlertMetric.NET_TX,
};

/** True for the condition types that compare a metric against a threshold. */
export function isMetricType(type: ConditionType): boolean {
  return METRIC_OF[type] !== undefined;
}

/** Kind of threshold input a metric type needs. */
export function thresholdKind(type: ConditionType): 'percent' | 'load' | 'rate' | undefined {
  switch (type) {
    case 'cpu':
    case 'mem':
    case 'disk':
    case 'swap':
      return 'percent';
    case 'load':
      return 'load';
    case 'netRx':
    case 'netTx':
      return 'rate';
    default:
      return undefined;
  }
}

/** Condition type of a metric (undefined for an unknown metric). */
export function typeOfMetric(metric: AlertMetric): ConditionType | undefined {
  return (Object.keys(METRIC_OF) as ConditionType[]).find((t) => METRIC_OF[t] === metric);
}

export type OperatorKey = 'gt' | 'gte' | 'lt' | 'lte';
export const OPERATOR_KEYS: readonly OperatorKey[] = ['gt', 'gte', 'lt', 'lte'];
const OPERATOR_OF: Readonly<Record<OperatorKey, AlertOperator>> = {
  gt: AlertOperator.GT,
  gte: AlertOperator.GTE,
  lt: AlertOperator.LT,
  lte: AlertOperator.LTE,
};
const OPERATOR_SIGN: Readonly<Record<OperatorKey, string>> = {
  gt: '>',
  gte: '≥',
  lt: '<',
  lte: '≤',
};

export function operatorKey(op: AlertOperator): OperatorKey {
  return OPERATOR_KEYS.find((k) => OPERATOR_OF[k] === op) ?? 'gt';
}

export type SeverityKey = 'critical' | 'warning' | 'info';
export const SEVERITY_KEYS: readonly SeverityKey[] = ['critical', 'warning', 'info'];
const SEVERITY_OF: Readonly<Record<SeverityKey, AlertSeverity>> = {
  critical: AlertSeverity.CRITICAL,
  warning: AlertSeverity.WARNING,
  info: AlertSeverity.INFO,
};

export function severityKey(severity: AlertSeverity): SeverityKey {
  return SEVERITY_KEYS.find((k) => SEVERITY_OF[k] === severity) ?? 'warning';
}

export type ScopeKind = 'all' | 'servers' | 'labels';

/**
 * Form model of the rule dialog. Numbers are strings because they bind to
 * native inputs; {@link formToRule} parses them after validation.
 */
export interface RuleFormModel {
  name: string;
  description: string;
  enabled: boolean;
  scopeKind: ScopeKind;
  serverIds: string[];
  labels: LabelRow[];
  type: ConditionType;
  operator: OperatorKey;
  threshold: string;
  mountpoint: string;
  forSeconds: string;
  /** Unit glob patterns, separated by comma, space or line break. */
  unitPatterns: string;
  eventKind: string;
  /** Auto-resolve of event conditions; "0" uses the panel default. */
  autoResolveSeconds: string;
  severity: SeverityKey;
  channelIds: string[];
  repeatSeconds: string;
  sendResolved: boolean;
}

type ScopeInit = Exclude<NonNullable<RuleInit['scope']>, AlertScope>;
type ConditionInit = Exclude<NonNullable<RuleInit['condition']>, AlertCondition>;

/** Model of a new rule. */
export function emptyRuleForm(settings: AlertRuleSettings): RuleFormModel {
  return {
    name: '',
    description: '',
    enabled: true,
    scopeKind: 'all',
    serverIds: [],
    labels: [],
    type: 'cpu',
    operator: 'gt',
    threshold: String(settings.defaults['cpu'] ?? 90),
    mountpoint: '',
    forSeconds: String(settings.forSecondsDefault),
    unitPatterns: '',
    eventKind: '',
    autoResolveSeconds: '0',
    severity: 'warning',
    channelIds: [],
    repeatSeconds: String(settings.repeatSecondsDefault),
    sendResolved: true,
  };
}

/** Model of an existing rule, for editing. */
export function ruleToForm(rule: AlertRule, settings: AlertRuleSettings): RuleFormModel {
  const model = emptyRuleForm(settings);
  model.name = rule.name;
  model.description = rule.description;
  model.enabled = rule.enabled;
  model.severity = severityKey(rule.severity);
  model.channelIds = [...rule.channelIds];
  model.repeatSeconds = String(rule.repeatIntervalSeconds);
  model.sendResolved = rule.sendResolved;

  const sel = rule.scope?.selector;
  if (sel?.case === 'serverIds') {
    model.scopeKind = 'servers';
    model.serverIds = [...sel.value.ids];
  } else if (sel?.case === 'labels') {
    model.scopeKind = 'labels';
    model.labels = labelsToRows(sel.value.match);
  }

  const kind = rule.condition?.kind;
  switch (kind?.case) {
    case 'metric':
      model.type = typeOfMetric(kind.value.metric) ?? 'cpu';
      model.operator = operatorKey(kind.value.operator);
      model.threshold = String(kind.value.threshold);
      model.mountpoint = kind.value.mountpoint;
      model.forSeconds = String(kind.value.forSeconds);
      break;
    case 'serverOffline':
      model.type = 'offline';
      model.forSeconds = String(kind.value.forSeconds);
      break;
    case 'unitFailed':
      model.type = 'unitFailed';
      model.unitPatterns = kind.value.unitPatterns.join(', ');
      model.autoResolveSeconds = String(kind.value.autoResolveSeconds);
      break;
    case 'agentEvent':
      model.type = 'agentEvent';
      model.eventKind = kind.value.kind;
      model.autoResolveSeconds = String(kind.value.autoResolveSeconds);
      break;
  }
  return model;
}

/** Splits a pattern list at commas and whitespace; drops empty entries and duplicates. */
export function splitList(text: string): string[] {
  return [...new Set(text.split(/[\s,;]+/).filter((p) => p !== ''))];
}

/** Parses a decimal number, accepting a comma as the decimal mark. */
export function parseDecimal(text: string): number {
  const t = text.trim().replace(',', '.');
  return /^-?\d+(\.\d+)?$/.test(t) ? Number(t) : Number.NaN;
}

/** Parses a non-negative whole number; NaN for anything else. */
export function parseWhole(text: string): number {
  const t = text.trim();
  return /^\d+$/.test(t) ? Number(t) : Number.NaN;
}

function scopeOf(model: RuleFormModel): ScopeInit['selector'] {
  switch (model.scopeKind) {
    case 'servers':
      return { case: 'serverIds', value: { ids: [...model.serverIds] } };
    case 'labels':
      return { case: 'labels', value: { match: rowsToLabels(model.labels) } };
    default:
      return { case: 'allServers', value: true };
  }
}

function conditionOf(model: RuleFormModel): ConditionInit['kind'] {
  const metric = METRIC_OF[model.type];
  if (metric !== undefined) {
    return {
      case: 'metric',
      value: {
        metric,
        operator: OPERATOR_OF[model.operator],
        threshold: parseDecimal(model.threshold),
        mountpoint: model.type === 'disk' ? model.mountpoint.trim() : '',
        forSeconds: parseWhole(model.forSeconds),
      },
    };
  }
  switch (model.type) {
    case 'offline':
      return { case: 'serverOffline', value: { forSeconds: parseWhole(model.forSeconds) } };
    case 'unitFailed':
      return {
        case: 'unitFailed',
        value: {
          unitPatterns: splitList(model.unitPatterns),
          autoResolveSeconds: parseWhole(model.autoResolveSeconds),
        },
      };
    default:
      return {
        case: 'agentEvent',
        value: {
          kind: model.eventKind.trim(),
          autoResolveSeconds: parseWhole(model.autoResolveSeconds),
        },
      };
  }
}

/**
 * Builds the rule message from a validated form model. `id` is empty for a
 * new rule. Only the fields of the chosen scope and condition are sent.
 */
export function formToRule(model: RuleFormModel, id: string): RuleInit {
  return {
    id,
    name: model.name.trim(),
    description: model.description.trim(),
    enabled: model.enabled,
    scope: { selector: scopeOf(model) },
    condition: { kind: conditionOf(model) },
    severity: SEVERITY_OF[model.severity],
    channelIds: [...model.channelIds],
    repeatIntervalSeconds: parseWhole(model.repeatSeconds),
    sendResolved: model.sendResolved,
  };
}

/** One-line summary of a condition, e.g. "CPU > 90 % für 5 min". */
export function conditionSummary(condition: AlertCondition | undefined, locale: string): string {
  const kind = condition?.kind;
  const B = TEXTE.alarme.bedingung;
  switch (kind?.case) {
    case 'metric': {
      const c = kind.value;
      const type = typeOfMetric(c.metric);
      const label = type ? B.kurzMetrik[type as keyof typeof B.kurzMetrik] : B.unbekannt;
      const mount = type === 'disk' ? ` ${c.mountpoint || B.alleMounts}` : '';
      const value = formatMetricValue(c.threshold, c.metric, locale);
      const sign = OPERATOR_SIGN[operatorKey(c.operator)];
      return B.metrik(
        `${label}${mount}`,
        sign,
        value,
        c.forSeconds ? formatDuration(c.forSeconds) : '',
      );
    }
    case 'serverOffline':
      return B.offline(formatDuration(kind.value.forSeconds));
    case 'unitFailed':
      return B.unitFailed(
        kind.value.unitPatterns.length ? kind.value.unitPatterns.join(', ') : B.alleUnits,
      );
    case 'agentEvent':
      return B.agentEvent(kind.value.kind);
    default:
      return B.unbekannt;
  }
}

/** One-line summary of a scope, with server names where known. */
export function scopeSummary(
  scope: AlertScope | undefined,
  serverNames: ReadonlyMap<string, string>,
): string {
  const sel = scope?.selector;
  const S = TEXTE.alarme.bereich;
  switch (sel?.case) {
    case 'serverIds': {
      const names = sel.value.ids.map((id) => serverNames.get(id) ?? id);
      return names.length <= 3 ? names.join(', ') : S.server(names.length);
    }
    case 'labels':
      return S.labels(
        Object.keys(sel.value.match)
          .sort()
          .map((k) => `${k}=${sel.value.match[k]}`)
          .join(', '),
      );
    default:
      return S.alle;
  }
}

/** Names of the channels of a rule, in rule order; unknown ids are shown as ids. */
export function channelNames(ids: readonly string[], channels: readonly AlertChannel[]): string {
  if (ids.length === 0) {
    return TEXTE.alarme.regeln.keineKanaele;
  }
  const byId = new Map(channels.map((c) => [c.id, c.name]));
  return ids.map((id) => byId.get(id) ?? id).join(', ');
}
