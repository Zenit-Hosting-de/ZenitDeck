import { PlaybookRunStatus, PlaybookStepStatus } from '../../../gen/zenitdeck/api/v1/playbooks_pb';
import type { BadgeView } from '../rollouts/rollout-view';
import { TEXTE } from '../../i18n/texte';

/**
 * Client side view of a playbook definition (the JSON of
 * `panel/internal/playbooks`). The panel validates every definition and every
 * parameter value again; the checks here only give early feedback.
 */
export type ParamType = 'string' | 'int' | 'bool' | 'enum' | 'list';

export interface ParamDef {
  name: string;
  label?: string;
  description?: string;
  type: ParamType;
  required?: boolean;
  default?: unknown;
  pattern?: string;
  min_length?: number;
  max_length?: number;
  min?: number;
  max?: number;
  options?: string[];
  min_items?: number;
  max_items?: number;
}

export interface WhenDef {
  facts?: Record<string, string[]>;
  param?: string;
}

export interface StepDef {
  id: string;
  name: string;
  kind: string;
  action: Record<string, unknown>;
  when?: WhenDef;
  continue_on_error?: boolean;
}

export interface PlaybookDef {
  name: string;
  title: string;
  description?: string;
  destructive?: boolean;
  parameters?: ParamDef[];
  steps: StepDef[];
}

/** Action kinds in the order of the editor. */
export const ACTION_KINDS = [
  'packages',
  'package_upgrade',
  'service',
  'sysctl',
  'time_sync',
  'user',
  'sudo',
  'ssh_keys',
  'firewall',
] as const;
export type ActionKind = (typeof ACTION_KINDS)[number];

/** How a field of an action is edited in the form. */
export type FieldKind = 'text' | 'list' | 'number' | 'bool' | 'map' | 'rules';

/** Fields of each action kind (form based step builder). */
export const ACTION_FIELDS: Record<ActionKind, readonly { key: string; kind: FieldKind }[]> = {
  packages: [
    { key: 'install', kind: 'list' },
    { key: 'remove', kind: 'list' },
    { key: 'timeout_seconds', kind: 'number' },
  ],
  package_upgrade: [
    { key: 'mode', kind: 'text' },
    { key: 'names', kind: 'list' },
    { key: 'autoremove', kind: 'bool' },
    { key: 'timeout_seconds', kind: 'number' },
  ],
  service: [
    { key: 'unit', kind: 'text' },
    { key: 'operation', kind: 'text' },
  ],
  sysctl: [
    { key: 'values', kind: 'map' },
    { key: 'persist', kind: 'bool' },
  ],
  time_sync: [{ key: 'servers', kind: 'list' }],
  user: [
    { key: 'name', kind: 'text' },
    { key: 'groups', kind: 'list' },
    { key: 'shell', kind: 'text' },
    { key: 'comment', kind: 'text' },
    { key: 'create_home', kind: 'bool' },
  ],
  sudo: [
    { key: 'user', kind: 'text' },
    { key: 'level', kind: 'text' },
  ],
  ssh_keys: [
    { key: 'user', kind: 'text' },
    { key: 'keys', kind: 'list' },
  ],
  firewall: [
    { key: 'input_policy', kind: 'text' },
    { key: 'rules', kind: 'rules' },
  ],
};

/** A sensible starting action for a new step of `kind`. */
export function defaultAction(kind: string): Record<string, unknown> {
  switch (kind) {
    case 'packages':
      return { install: [] };
    case 'package_upgrade':
      return { mode: 'security' };
    case 'service':
      return { unit: '', operation: 'restart' };
    case 'sysctl':
      return { values: {}, persist: true };
    case 'time_sync':
      return { servers: [] };
    case 'user':
      return { name: '', create_home: true };
    case 'sudo':
      return { user: '', level: 'full' };
    case 'ssh_keys':
      return { user: '', keys: [] };
    case 'firewall':
      return { input_policy: 'drop', rules: [] };
  }
  return {};
}

/** An empty definition for "Playbook erstellen". */
export function emptyDefinition(): PlaybookDef {
  return {
    name: '',
    title: '',
    description: '',
    parameters: [],
    steps: [{ id: 'schritt-1', name: '', kind: 'service', action: defaultAction('service') }],
  };
}

/** Parses definition JSON; throws a SyntaxError or an Error with a German message. */
export function parseDefinition(json: string): PlaybookDef {
  const v: unknown = JSON.parse(json);
  if (typeof v !== 'object' || v === null || Array.isArray(v)) {
    throw new Error('kein JSON-Objekt');
  }
  const d = v as Partial<PlaybookDef>;
  if (!Array.isArray(d.steps)) {
    throw new Error('steps fehlt');
  }
  return {
    name: typeof d.name === 'string' ? d.name : '',
    title: typeof d.title === 'string' ? d.title : '',
    description: typeof d.description === 'string' ? d.description : '',
    destructive: d.destructive === true ? true : undefined,
    parameters: Array.isArray(d.parameters) ? d.parameters : [],
    steps: d.steps,
  };
}

/** Pretty JSON of a definition with empty optional fields removed. */
export function definitionJson(d: PlaybookDef): string {
  const out: PlaybookDef = {
    name: d.name,
    title: d.title,
    ...(d.description ? { description: d.description } : {}),
    ...(d.destructive ? { destructive: true } : {}),
    ...(d.parameters && d.parameters.length > 0 ? { parameters: d.parameters } : {}),
    steps: d.steps.map((s) => {
      const step: StepDef = { id: s.id, name: s.name, kind: s.kind, action: s.action };
      const when = cleanWhen(s.when);
      if (when) {
        step.when = when;
      }
      if (s.continue_on_error) {
        step.continue_on_error = true;
      }
      return step;
    }),
  };
  return JSON.stringify(out, null, 2);
}

function cleanWhen(w: WhenDef | undefined): WhenDef | undefined {
  if (!w) {
    return undefined;
  }
  const facts = Object.fromEntries(
    Object.entries(w.facts ?? {}).filter(([, v]) => Array.isArray(v) && v.length > 0),
  );
  const out: WhenDef = {};
  if (Object.keys(facts).length > 0) {
    out.facts = facts;
  }
  if (w.param) {
    out.param = w.param;
  }
  return out.facts || out.param ? out : undefined;
}

// ---- list / map / rules text conversion for the form -----------------------

/** A list field as text: one entry per line, or a `${param}` reference. */
export function listToText(v: unknown): string {
  if (typeof v === 'string') {
    return v;
  }
  return Array.isArray(v) ? v.map(String).join('\n') : '';
}

const PARAM_REF = /^\$\{[a-z][a-z0-9_]*\}$/;

/** Text of a list field back to its JSON value. */
export function textToList(text: string): string[] | string {
  const t = text.trim();
  if (PARAM_REF.test(t)) {
    return t;
  }
  return text
    .split('\n')
    .map((l) => l.trim())
    .filter((l) => l !== '');
}

/** "key=value" lines of a map field. */
export function mapToText(v: unknown): string {
  if (typeof v !== 'object' || v === null || Array.isArray(v)) {
    return '';
  }
  return Object.entries(v as Record<string, unknown>)
    .map(([k, val]) => `${k}=${String(val)}`)
    .join('\n');
}

export function textToMap(text: string): Record<string, string> {
  const out: Record<string, string> = {};
  for (const line of text.split('\n')) {
    const i = line.indexOf('=');
    if (i <= 0) {
      continue;
    }
    out[line.slice(0, i).trim()] = line.slice(i + 1).trim();
  }
  return out;
}

/** A firewall rule of the action JSON. */
export interface RuleDef {
  action: string;
  protocol: string;
  ports?: (string | number)[];
  sources?: string[] | string;
  comment?: string;
  direction?: string;
}

/** Firewall rules as lines "action protocol [ports] [sources]". */
export function rulesToText(v: unknown): string {
  if (!Array.isArray(v)) {
    return '';
  }
  return (v as RuleDef[])
    .map((r) => {
      const parts = [r.action, r.protocol];
      const ports = (r.ports ?? []).map(String).join(',');
      const sources = Array.isArray(r.sources) ? r.sources.join(',') : (r.sources ?? '');
      if (ports || sources) {
        parts.push(ports || '-');
      }
      if (sources) {
        parts.push(sources);
      }
      return parts.join(' ');
    })
    .join('\n');
}

export function textToRules(text: string): RuleDef[] {
  const out: RuleDef[] = [];
  for (const line of text.split('\n')) {
    const f = line.trim().split(/\s+/).filter((x) => x !== '');
    if (f.length < 2) {
      continue;
    }
    const r: RuleDef = { action: f[0], protocol: f[1] };
    if (f[2] && f[2] !== '-') {
      r.ports = f[2].split(',').map((p) => (/^\d+$/.test(p) ? Number(p) : p));
    }
    if (f[3]) {
      r.sources = PARAM_REF.test(f[3]) ? f[3] : f[3].split(',');
    }
    out.push(r);
  }
  return out;
}

// ---- parameter values (run wizard) ----------------------------------------

/** Form values of the parameters: text for string/int/enum/list, boolean for bool. */
export type ParamValues = Record<string, string | boolean>;

/** Initial form values from the defaults. */
export function initialParamValues(params: readonly ParamDef[]): ParamValues {
  const out: ParamValues = {};
  for (const p of params) {
    const d = p.default;
    switch (p.type) {
      case 'bool':
        out[p.name] = d === true;
        break;
      case 'list':
        out[p.name] = Array.isArray(d) ? d.map(String).join('\n') : '';
        break;
      case 'enum':
        out[p.name] = typeof d === 'string' ? d : (p.options?.[0] ?? '');
        break;
      default:
        out[p.name] = d === undefined || d === null ? '' : String(d);
    }
  }
  return out;
}

const E = TEXTE.playbooks.wizard.fehler;

const MAX_PATTERN_LENGTH = 256;

interface GroupState {
  hasVariableQuantifier: boolean;
  hasAlternation: boolean;
}

interface QuantifierInfo {
  variable: boolean;
  repeating: boolean;
  end: number;
}

function readQuantifier(pattern: string, index: number): QuantifierInfo | undefined {
  const ch = pattern[index];
  if (ch === '+' || ch === '*') {
    const lazy = pattern[index + 1] === '?' ? 1 : 0;
    return { variable: true, repeating: true, end: index + lazy };
  }
  if (ch === '?') {
    const lazy = pattern[index + 1] === '?' ? 1 : 0;
    return { variable: true, repeating: false, end: index + lazy };
  }
  if (ch === '{') {
    const m = /^\{(\d+)(?:,(\d*))?\}/.exec(pattern.slice(index));
    if (!m) {
      return undefined;
    }
    const min = Number(m[1]);
    const hasComma = m[0].includes(',');
    const max = hasComma ? (m[2] === '' ? Infinity : Number(m[2])) : min;
    let end = index + m[0].length - 1;
    if (pattern[end + 1] === '?') {
      end++;
    }
    return {
      variable: max !== min,
      repeating: max > 1,
      end,
    };
  }
  return undefined;
}

/**
 * Checks whether a regex source string is safe to compile and run with
 * JavaScript's backtracking RegExp engine. Rejects patterns longer than 256
 * characters, backreferences, unbalanced groups/classes, and repeated groups
 * that contain variable quantifiers or alternation (e.g. `(a+)+`, `(a|aa)+`).
 */
export function isSafePattern(pattern: string): boolean {
  if (pattern.length > MAX_PATTERN_LENGTH) {
    return false;
  }
  const stack: GroupState[] = [{ hasVariableQuantifier: false, hasAlternation: false }];
  let inClass = false;
  for (let i = 0; i < pattern.length; i++) {
    const ch = pattern[i];
    if (ch === '\\') {
      const next = pattern[++i];
      if (!inClass && next !== undefined && ((next >= '1' && next <= '9') || next === 'k')) {
        return false;
      }
      continue;
    }
    if (inClass) {
      if (ch === ']') {
        inClass = false;
      }
      continue;
    }
    if (ch === '[') {
      inClass = true;
      continue;
    }
    if (ch === '(') {
      stack.push({ hasVariableQuantifier: false, hasAlternation: false });
      if (pattern[i + 1] === '?') {
        if (pattern[i + 2] === ':' || pattern[i + 2] === '=' || pattern[i + 2] === '!') {
          i += 2;
        } else if (
          pattern[i + 2] === '<' &&
          (pattern[i + 3] === '=' || pattern[i + 3] === '!')
        ) {
          i += 3;
        } else if (pattern[i + 2] === '<') {
          const close = pattern.indexOf('>', i + 3);
          if (close === -1) {
            return false;
          }
          i = close;
        }
      }
      continue;
    }
    if (ch === '|') {
      stack[stack.length - 1].hasAlternation = true;
      continue;
    }
    if (ch === ')') {
      if (stack.length === 1) {
        return false;
      }
      const group = stack.pop()!;
      const q = readQuantifier(pattern, i + 1);
      const parent = stack[stack.length - 1];
      if (q) {
        if (q.repeating && (group.hasVariableQuantifier || group.hasAlternation)) {
          return false;
        }
        if (q.variable) {
          parent.hasVariableQuantifier = true;
        }
        i = q.end;
      }
      if (group.hasVariableQuantifier) {
        parent.hasVariableQuantifier = true;
      }
      if (group.hasAlternation) {
        parent.hasAlternation = true;
      }
      continue;
    }
    const q = readQuantifier(pattern, i);
    if (q) {
      if (q.variable) {
        stack[stack.length - 1].hasVariableQuantifier = true;
      }
      i = q.end;
    }
  }
  return stack.length === 1 && !inClass;
}

function fullMatch(pattern: string, s: string): boolean {
  if (!isSafePattern(pattern)) {
    return true; // the panel validates with RE2
  }
  try {
    return new RegExp(`^(?:${pattern})$`, 'u').test(s);
  } catch {
    return true; // the panel decides
  }
}

function stringError(p: ParamDef, s: string): string | undefined {
  const n = [...s].length;
  const max = p.max_length && p.max_length > 0 ? p.max_length : 4096;
  const min = p.min_length ?? 0;
  if (n < min || n > max) {
    return E.laenge(min, max);
  }
  if (p.pattern && !fullMatch(p.pattern, s)) {
    return E.muster;
  }
  return undefined;
}

/** Validation error of one parameter value, or undefined. */
export function paramError(p: ParamDef, value: string | boolean, listMax: number): string | undefined {
  if (p.type === 'bool') {
    return undefined;
  }
  const text = String(value);
  switch (p.type) {
    case 'int': {
      if (text.trim() === '') {
        return p.required && p.default === undefined ? E.pflicht : undefined;
      }
      if (!/^-?\d+$/.test(text.trim())) {
        return E.ganzzahl;
      }
      const n = Number(text);
      if (p.min !== undefined && n < p.min) {
        return E.min(p.min);
      }
      if (p.max !== undefined && n > p.max) {
        return E.max(p.max);
      }
      return undefined;
    }
    case 'enum':
      return p.options?.includes(text) ? undefined : E.option;
    case 'list': {
      const items = textToItems(text);
      const max = p.max_items && p.max_items > 0 ? p.max_items : listMax;
      const min = p.min_items ?? 0;
      if (p.required && items.length === 0) {
        return E.pflicht;
      }
      if (items.length < min || items.length > max) {
        return E.eintraege(min, max);
      }
      if (new Set(items).size !== items.length) {
        return E.doppelt;
      }
      for (const it of items) {
        const err = stringError(p, it);
        if (err) {
          return err;
        }
      }
      return undefined;
    }
    default:
      if (text === '') {
        return p.required ? E.pflicht : undefined;
      }
      return stringError(p, text);
  }
}

function textToItems(text: string): string[] {
  return text
    .split('\n')
    .map((l) => l.trim())
    .filter((l) => l !== '');
}

/** Errors of all parameters (name -> message). */
export function paramErrors(
  params: readonly ParamDef[],
  values: ParamValues,
  listMax: number,
): Record<string, string> {
  const out: Record<string, string> = {};
  for (const p of params) {
    const err = paramError(p, values[p.name] ?? '', listMax);
    if (err) {
      out[p.name] = err;
    }
  }
  return out;
}

/** The params JSON object for PlanPlaybook. Empty int values are left out (default). */
export function toParamsJson(params: readonly ParamDef[], values: ParamValues): string {
  const out: Record<string, unknown> = {};
  for (const p of params) {
    const v = values[p.name];
    switch (p.type) {
      case 'bool':
        out[p.name] = v === true;
        break;
      case 'int':
        if (String(v ?? '').trim() !== '') {
          out[p.name] = Number(v);
        }
        break;
      case 'list':
        out[p.name] = textToItems(String(v ?? ''));
        break;
      default:
        if (String(v ?? '') !== '' || p.default === undefined) {
          out[p.name] = String(v ?? '');
        }
    }
  }
  return JSON.stringify(out);
}

// ---- status views ------------------------------------------------------------

const RS = TEXTE.playbooks.status;
const SS = TEXTE.playbooks.schrittStatus;

/** Badge of a run status. */
export function runStatusView(s: PlaybookRunStatus): BadgeView {
  switch (s) {
    case PlaybookRunStatus.PLANNED:
      return { badge: 'info', text: RS.planned };
    case PlaybookRunStatus.RUNNING:
      return { badge: 'info', text: RS.running };
    case PlaybookRunStatus.SUCCEEDED:
      return { badge: 'success', text: RS.succeeded };
    case PlaybookRunStatus.FAILED:
      return { badge: 'danger', text: RS.failed };
    case PlaybookRunStatus.ABORTED:
      return { badge: 'warning', text: RS.aborted };
    case PlaybookRunStatus.EXPIRED:
      return { badge: 'neutral', text: RS.expired };
  }
  return { badge: 'neutral', text: RS.unbekannt };
}

/** Badge of a step status. */
export function runStepStatusView(s: PlaybookStepStatus): BadgeView {
  switch (s) {
    case PlaybookStepStatus.PENDING:
      return { badge: 'neutral', text: SS.pending };
    case PlaybookStepStatus.RUNNING:
      return { badge: 'info', text: SS.running };
    case PlaybookStepStatus.SUCCEEDED:
      return { badge: 'success', text: SS.succeeded };
    case PlaybookStepStatus.FAILED:
      return { badge: 'danger', text: SS.failed };
    case PlaybookStepStatus.SKIPPED:
      return { badge: 'neutral', text: SS.skipped };
    case PlaybookStepStatus.FAILED_IGNORED:
      return { badge: 'warning', text: SS.failedIgnored };
  }
  return { badge: 'neutral', text: SS.unbekannt };
}

/** German name of an action kind. */
export function kindText(kind: string): string {
  return TEXTE.playbooks.aktionArten[kind] ?? kind;
}
