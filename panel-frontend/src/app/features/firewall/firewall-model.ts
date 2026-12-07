import { create } from '@bufbuild/protobuf';
import type { ZBadgeStatus } from 'zenit-ui';
import {
  FirewallApplyState,
  FirewallDirection,
  FirewallPolicy,
  FirewallProtocol,
  FirewallRuleSchema,
  FirewallRulesetSchema,
  FirewallVerdict,
  FirewallWarningKind,
  FirewallWarningSeverity,
  type FirewallRule,
  type FirewallRuleset,
  type FirewallRulesetDiff,
  type FirewallWarning,
} from '../../../gen/zenitdeck/api/v1/firewall_pb';
import { formatPorts, type PortRangeValue } from './validation';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.firewall;

export type Direction = 'in' | 'out';
export type Action = 'accept' | 'drop' | 'reject';
export type Protocol = 'tcp' | 'udp' | 'icmp' | 'any';
export type Policy = 'accept' | 'drop';
/** Forward policy; `unchanged` leaves the backend setting alone. */
export type ForwardPolicy = Policy | 'unchanged';

/** One rule of the local draft, in plain values. */
export interface DraftRule {
  /** Local key for change tracking in templates (`@for track`); never sent. */
  readonly key: string;
  /** Stable id of the panel; empty for new rules (the panel derives one). */
  readonly id: string;
  readonly direction: Direction;
  readonly action: Action;
  readonly protocol: Protocol;
  readonly ports: readonly PortRangeValue[];
  readonly sources: readonly string[];
  readonly destinations: readonly string[];
  readonly iface: string;
  readonly comment: string;
  readonly log: boolean;
}

/** The ruleset being edited: default policies and ordered rules. */
export interface Draft {
  readonly inputPolicy: Policy;
  readonly forwardPolicy: ForwardPolicy;
  readonly rules: readonly DraftRule[];
}

let nextKey = 0;

/** A fresh local key for a draft rule. */
export function newRuleKey(): string {
  return `r${++nextKey}`;
}

/** An empty draft: incoming traffic dropped, no rules. */
export function emptyDraft(): Draft {
  return { inputPolicy: 'drop', forwardPolicy: 'unchanged', rules: [] };
}

const DIRECTIONS: Record<FirewallDirection, Direction | undefined> = {
  [FirewallDirection.UNSPECIFIED]: undefined,
  [FirewallDirection.IN]: 'in',
  [FirewallDirection.OUT]: 'out',
};
const ACTIONS: Record<FirewallVerdict, Action | undefined> = {
  [FirewallVerdict.UNSPECIFIED]: undefined,
  [FirewallVerdict.ACCEPT]: 'accept',
  [FirewallVerdict.DROP]: 'drop',
  [FirewallVerdict.REJECT]: 'reject',
};
const PROTOCOLS: Record<FirewallProtocol, Protocol | undefined> = {
  [FirewallProtocol.UNSPECIFIED]: undefined,
  [FirewallProtocol.TCP]: 'tcp',
  [FirewallProtocol.UDP]: 'udp',
  [FirewallProtocol.ICMP]: 'icmp',
  [FirewallProtocol.ANY]: 'any',
};

/** The protocol as its short name ("tcp"); `any` for unspecified values. */
export function protocolName(p: FirewallProtocol): Protocol {
  return PROTOCOLS[p] ?? 'any';
}

/** Converts a rule of the API into a draft rule. */
export function toDraftRule(rule: FirewallRule): DraftRule {
  return {
    key: newRuleKey(),
    id: rule.id,
    direction: DIRECTIONS[rule.direction] ?? 'in',
    action: ACTIONS[rule.action] ?? 'accept',
    protocol: PROTOCOLS[rule.protocol] ?? 'any',
    ports: rule.ports.map((p) => ({ from: p.from, to: p.to === 0 ? p.from : p.to })),
    sources: [...rule.sources],
    destinations: [...rule.destinations],
    iface: rule.interface,
    comment: rule.comment,
    log: rule.log,
  };
}

/** Converts a ruleset of the API (or none) into a draft. */
export function toDraft(ruleset: FirewallRuleset | undefined): Draft {
  if (!ruleset) {
    return emptyDraft();
  }
  return {
    inputPolicy: ruleset.inputPolicy === FirewallPolicy.ACCEPT ? 'accept' : 'drop',
    forwardPolicy:
      ruleset.forwardPolicy === FirewallPolicy.ACCEPT
        ? 'accept'
        : ruleset.forwardPolicy === FirewallPolicy.DROP
          ? 'drop'
          : 'unchanged',
    rules: ruleset.rules.map(toDraftRule),
  };
}

const POLICY_ENUM: Record<ForwardPolicy, FirewallPolicy> = {
  accept: FirewallPolicy.ACCEPT,
  drop: FirewallPolicy.DROP,
  unchanged: FirewallPolicy.UNSPECIFIED,
};
const DIRECTION_ENUM: Record<Direction, FirewallDirection> = {
  in: FirewallDirection.IN,
  out: FirewallDirection.OUT,
};
const ACTION_ENUM: Record<Action, FirewallVerdict> = {
  accept: FirewallVerdict.ACCEPT,
  drop: FirewallVerdict.DROP,
  reject: FirewallVerdict.REJECT,
};
const PROTOCOL_ENUM: Record<Protocol, FirewallProtocol> = {
  tcp: FirewallProtocol.TCP,
  udp: FirewallProtocol.UDP,
  icmp: FirewallProtocol.ICMP,
  any: FirewallProtocol.ANY,
};

/** Converts a draft rule into the API message. Single ports are sent with `to` = 0. */
export function toApiRule(rule: DraftRule): FirewallRule {
  const portsAllowed = rule.protocol === 'tcp' || rule.protocol === 'udp';
  return create(FirewallRuleSchema, {
    id: rule.id,
    direction: DIRECTION_ENUM[rule.direction],
    action: ACTION_ENUM[rule.action],
    protocol: PROTOCOL_ENUM[rule.protocol],
    ports: portsAllowed
      ? rule.ports.map((p) => ({ from: p.from, to: p.to > p.from ? p.to : 0 }))
      : [],
    sources: [...rule.sources],
    destinations: [...rule.destinations],
    interface: rule.iface,
    comment: rule.comment.trim(),
    log: rule.log,
  });
}

/** Converts a draft into the API message. */
export function toApiRuleset(draft: Draft): FirewallRuleset {
  return create(FirewallRulesetSchema, {
    inputPolicy: POLICY_ENUM[draft.inputPolicy],
    forwardPolicy: POLICY_ENUM[draft.forwardPolicy],
    rules: draft.rules.map(toApiRule),
  });
}

/** Content of a rule without id and key, for comparisons. */
function contentKey(rule: DraftRule): string {
  return JSON.stringify([
    rule.direction,
    rule.action,
    rule.protocol,
    rule.protocol === 'tcp' || rule.protocol === 'udp' ? rule.ports : [],
    [...rule.sources].sort(),
    [...rule.destinations].sort(),
    rule.iface,
    rule.comment.trim(),
    rule.log,
  ]);
}

/** True if both drafts describe the same ruleset (ids and local keys ignored). */
export function sameDraft(a: Draft, b: Draft): boolean {
  return (
    a.inputPolicy === b.inputPolicy &&
    a.forwardPolicy === b.forwardPolicy &&
    a.rules.length === b.rules.length &&
    a.rules.every((r, i) => contentKey(r) === contentKey(b.rules[i] as DraftRule))
  );
}

/**
 * First pair of rules with the same match and verdict (the panel rejects
 * duplicates), as 1-based numbers; `undefined` if there is none. The
 * comment is part of the content, like in the panel.
 */
export function firstDuplicateRule(rules: readonly DraftRule[]): [number, number] | undefined {
  const seen = new Map<string, number>();
  for (const [i, rule] of rules.entries()) {
    const key = contentKey(rule);
    const first = seen.get(key);
    if (first !== undefined) {
      return [first + 1, i + 1];
    }
    seen.set(key, i);
  }
  return undefined;
}

/** Error of the draft as a whole (rule count, duplicates); `undefined` if fine. */
export function draftError(draft: Draft, maxRules: number): string | undefined {
  if (draft.rules.length > maxRules) {
    return T.regeln.zuViele(maxRules);
  }
  const dup = firstDuplicateRule(draft.rules);
  return dup ? T.regeln.doppelt(dup[0], dup[1]) : undefined;
}

/** Moves the rule at `index` by `delta` positions; out of range returns the draft unchanged. */
export function moveRule(draft: Draft, index: number, delta: number): Draft {
  const target = index + delta;
  if (index < 0 || index >= draft.rules.length || target < 0 || target >= draft.rules.length) {
    return draft;
  }
  const rules = [...draft.rules];
  const [rule] = rules.splice(index, 1);
  rules.splice(target, 0, rule as DraftRule);
  return { ...draft, rules };
}

/** Replaces (index >= 0) or appends (index < 0) a rule. */
export function putRule(draft: Draft, index: number, rule: DraftRule): Draft {
  if (index < 0 || index >= draft.rules.length) {
    return { ...draft, rules: [...draft.rules, rule] };
  }
  return { ...draft, rules: draft.rules.map((r, i) => (i === index ? rule : r)) };
}

/** Removes the rule at `index`. */
export function removeRule(draft: Draft, index: number): Draft {
  return { ...draft, rules: draft.rules.filter((_, i) => i !== index) };
}

/** A rule of the table, formatted for display. */
export interface RuleRow {
  readonly key: string;
  readonly number: number;
  readonly direction: string;
  readonly action: string;
  readonly actionStatus: ZBadgeStatus;
  readonly protocol: string;
  readonly ports: string;
  readonly sources: string;
  readonly destinations: string;
  /** Interface and logging, as an addition below the destinations. */
  readonly extra: string;
  readonly comment: string;
}

/** Formats the draft rules for the table. */
export function toRuleRows(rules: readonly DraftRule[]): RuleRow[] {
  return rules.map((r, i) => {
    const portsAllowed = r.protocol === 'tcp' || r.protocol === 'udp';
    const extra = [
      r.iface ? T.regeln.schnittstelle(r.iface) : '',
      r.log ? T.regeln.protokolliert : '',
    ].filter((s) => s);
    return {
      key: r.key,
      number: i + 1,
      direction: T.richtung[r.direction],
      action: T.aktion[r.action],
      actionStatus:
        r.action === 'accept' ? 'success' : r.action === 'reject' ? 'warning' : 'danger',
      protocol: T.protokoll[r.protocol],
      ports: !portsAllowed ? '–' : r.ports.length > 0 ? formatPorts(r.ports) : T.regeln.alle,
      sources: r.sources.length > 0 ? r.sources.join(', ') : T.regeln.beliebig,
      destinations: r.destinations.length > 0 ? r.destinations.join(', ') : T.regeln.beliebig,
      extra: extra.join(', '),
      comment: r.comment,
    };
  });
}

/** A warning, translated and classified for display. */
export interface WarningView {
  /** German sentence for the code (falls back to the panel's English message). */
  readonly text: string;
  /** "Regel 3" or "Standard-Richtlinie". */
  readonly source: string;
  /** "22/tcp" or empty. */
  readonly port: string;
  /** True if it may lock the operator out (SSH or panel connection, or anything blocked). */
  readonly lockout: boolean;
}

/** True if the warning may lock out SSH or the agent connection, or blocks for every address. */
export function isLockout(w: FirewallWarning): boolean {
  return (
    w.kind === FirewallWarningKind.SSH ||
    w.kind === FirewallWarningKind.PANEL ||
    w.severity === FirewallWarningSeverity.BLOCKED
  );
}

/** Translates the warnings; lockout warnings first, stable otherwise. */
export function toWarningViews(warnings: readonly FirewallWarning[]): WarningView[] {
  const views = warnings.map((w) => ({
    text: T.warnung.codes[w.code] ?? w.message,
    source: w.ruleIndex < 0 ? T.warnung.richtlinie : T.warnung.regel(w.ruleIndex + 1),
    port: w.port > 0 ? T.warnung.port(protocolName(w.protocol), w.port) : '',
    lockout: isLockout(w),
  }));
  return [...views.filter((v) => v.lockout), ...views.filter((v) => !v.lockout)];
}

/** Short German summary of a diff ("2 Regeln kommen hinzu, …"); empty if unchanged. */
export function diffSummary(diff: FirewallRulesetDiff | undefined): string {
  if (!diff || diff.unchanged) {
    return '';
  }
  const parts = [
    diff.added.length > 0 ? T.plan.hinzu(diff.added.length) : '',
    diff.removed.length > 0 ? T.plan.weg(diff.removed.length) : '',
    diff.inputPolicyChanged ? T.plan.eingehendGeaendert : '',
    diff.forwardPolicyChanged ? T.plan.weiterleitungGeaendert : '',
    diff.reordered ? T.plan.umsortiert : '',
  ];
  return parts.filter((p) => p).join(', ');
}

/** Display of an apply state. */
export interface ApplyStateView {
  readonly key: string;
  readonly text: string;
  readonly badge: ZBadgeStatus;
  /** No further change is expected. */
  readonly final: boolean;
}

const STATE_KEYS: Record<FirewallApplyState, string> = {
  [FirewallApplyState.UNSPECIFIED]: 'unknown',
  [FirewallApplyState.PLANNED]: 'planned',
  [FirewallApplyState.APPLIED]: 'applied',
  [FirewallApplyState.CONFIRMED]: 'confirmed',
  [FirewallApplyState.ROLLED_BACK]: 'rolled_back',
  [FirewallApplyState.FAILED]: 'failed',
};
const STATE_BADGES: Record<string, ZBadgeStatus> = {
  unknown: 'neutral',
  planned: 'info',
  applied: 'warning',
  confirmed: 'success',
  rolled_back: 'warning',
  failed: 'danger',
};

/** Badge, text and finality of an apply state. */
export function applyStateView(state: FirewallApplyState): ApplyStateView {
  const key = STATE_KEYS[state] ?? 'unknown';
  return {
    key,
    text: T.anwendung.zustand[key] ?? key,
    badge: STATE_BADGES[key] ?? 'neutral',
    final:
      state === FirewallApplyState.CONFIRMED ||
      state === FirewallApplyState.ROLLED_BACK ||
      state === FirewallApplyState.FAILED,
  };
}

/** Whole seconds from `now` until `deadline`, at least 0. */
export function secondsLeft(deadline: Date, now: Date): number {
  return Math.max(0, Math.ceil((deadline.getTime() - now.getTime()) / 1000));
}

/** "1:05" for 65 seconds. */
export function formatCountdown(seconds: number): string {
  const s = Math.max(0, Math.floor(seconds));
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, '0')}`;
}

/** "60 Sekunden", "2 Minuten". */
export function formatSeconds(seconds: number): string {
  return T.sekunden(seconds);
}
