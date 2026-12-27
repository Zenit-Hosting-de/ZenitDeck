/**
 * Turns the JSON schema of a cluster type (Provider.ConfigSchema, e.g.
 * panel/internal/clustertypes/kubedist/schemas/k3s.json) into form fields,
 * holds their values and builds the configuration JSON from them.
 *
 * Supported: objects (nested, optional objects become a switchable group),
 * strings (with `enum` a select), integers, booleans and arrays of strings
 * (one entry per line). Everything else is ignored, so a newer schema never
 * breaks the wizard; the panel validates the whole configuration again.
 * Labels and hints come from the feature texts keyed by the dotted path;
 * unknown fields fall back to the property name and the schema description.
 */
import {
  checkCidr,
  cidrContains,
  cidrOverlap,
  isCron5,
  isEndpoint,
  isHostOrIp,
  isServerUrl,
  parseCidr,
  parseIp,
} from './net-validation';
import { TEXTE } from '../../i18n/texte';

/** Kind of a generated form field. */
export type SchemaFieldKind = 'enum' | 'string' | 'integer' | 'boolean' | 'list' | 'group';

/** One option of an enum field. */
export interface SchemaOption {
  readonly value: string;
  readonly label: string;
}

/** A form field generated from a schema property. */
export interface SchemaField {
  /** Property name. */
  readonly key: string;
  /** Dotted path from the root, e.g. `etcd_snapshots.s3.bucket`; the key of the value map. */
  readonly path: string;
  readonly kind: SchemaFieldKind;
  readonly label: string;
  readonly hint: string;
  /** Required inside its object. */
  readonly required: boolean;
  /** Options of an `enum` field, in schema order. */
  readonly options: readonly SchemaOption[];
  /** Schema default as form value ('' / false if none). */
  readonly defaultValue: string | boolean;
  readonly pattern?: RegExp;
  readonly maxLength?: number;
  readonly maxItems?: number;
  readonly minimum?: number;
  readonly maximum?: number;
  /**
   * Group only: true if the object is optional and has required fields of its
   * own (e.g. the S3 target); the form shows a switch that enables it.
   */
  readonly optionalGroup: boolean;
  /** Fields of a group. */
  readonly children: readonly SchemaField[];
}

/** Form values keyed by {@link SchemaField.path}; optional groups by `path` (boolean = enabled). */
export type SchemaValues = Readonly<Record<string, string | boolean>>;

/** Errors keyed by path; only fields with an error are present. */
export type SchemaErrors = Readonly<Record<string, string>>;

type JsonObject = Record<string, unknown>;

function isObject(v: unknown): v is JsonObject {
  return typeof v === 'object' && v !== null && !Array.isArray(v);
}

function str(v: unknown): string | undefined {
  return typeof v === 'string' ? v : undefined;
}

function num(v: unknown): number | undefined {
  return typeof v === 'number' && Number.isFinite(v) ? v : undefined;
}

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

function compile(pattern: string | undefined): RegExp | undefined {
  if (!pattern || !isSafePattern(pattern)) {
    return undefined;
  }
  try {
    return new RegExp(pattern);
  } catch {
    return undefined;
  }
}

/**
 * Parses a schema text into fields. Properties listed in `exclude` (dotted
 * paths, e.g. `version`, which the wizard asks for separately) are skipped.
 * Throws on text that is no JSON object schema.
 */
export function parseConfigSchema(text: string, exclude: readonly string[] = []): SchemaField[] {
  const root: unknown = JSON.parse(text);
  if (!isObject(root) || !isObject(root['properties'])) {
    throw new Error('config schema has no properties');
  }
  return objectFields(root, '', new Set(exclude));
}

function objectFields(
  obj: JsonObject,
  prefix: string,
  exclude: ReadonlySet<string>,
): SchemaField[] {
  const props = isObject(obj['properties']) ? obj['properties'] : {};
  const required = new Set(
    Array.isArray(obj['required']) ? obj['required'].filter((r) => typeof r === 'string') : [],
  );
  const out: SchemaField[] = [];
  for (const [key, raw] of Object.entries(props)) {
    const path = prefix ? `${prefix}.${key}` : key;
    if (exclude.has(path) || !isObject(raw)) {
      continue;
    }
    const field = toField(key, path, raw, required.has(key), exclude);
    if (field) {
      out.push(field);
    }
  }
  return out;
}

function toField(
  key: string,
  path: string,
  raw: JsonObject,
  required: boolean,
  exclude: ReadonlySet<string>,
): SchemaField | undefined {
  const texts = TEXTE.k8sProvisioning.konfiguration.felder[path];
  const label = texts?.label ?? key;
  const hint = texts?.hinweis ?? str(raw['description']) ?? '';
  const base = {
    key,
    path,
    label,
    hint,
    required,
    options: [] as SchemaOption[],
    optionalGroup: false,
    children: [] as SchemaField[],
  };
  const type = raw['type'];
  if (type === 'object') {
    const children = objectFields(raw, path, exclude);
    if (children.length === 0) {
      return undefined;
    }
    const hasRequired = Array.isArray(raw['required']) && raw['required'].length > 0;
    return {
      ...base,
      kind: 'group',
      defaultValue: false,
      optionalGroup: !required && hasRequired,
      children,
    };
  }
  if (type === 'string' && Array.isArray(raw['enum'])) {
    const values = raw['enum'].filter((v): v is string => typeof v === 'string');
    const names = TEXTE.k8sProvisioning.konfiguration.werte;
    return {
      ...base,
      kind: 'enum',
      options: values.map((v) => ({ value: v, label: names[`${path}=${v}`] ?? v })),
      defaultValue: str(raw['default']) ?? (required ? (values[0] ?? '') : ''),
    };
  }
  if (type === 'string') {
    return {
      ...base,
      kind: 'string',
      defaultValue: str(raw['default']) ?? '',
      pattern: compile(str(raw['pattern'])),
      maxLength: num(raw['maxLength']),
    };
  }
  if (type === 'integer') {
    const def = num(raw['default']);
    return {
      ...base,
      kind: 'integer',
      defaultValue: def === undefined ? '' : String(def),
      minimum: num(raw['minimum']),
      maximum: num(raw['maximum']),
    };
  }
  if (type === 'boolean') {
    return { ...base, kind: 'boolean', defaultValue: raw['default'] === true };
  }
  if (type === 'array' && isObject(raw['items']) && raw['items']['type'] === 'string') {
    return {
      ...base,
      kind: 'list',
      defaultValue: Array.isArray(raw['default']) ? raw['default'].join('\n') : '',
      maxItems: num(raw['maxItems']),
      maxLength: num(raw['items']['maxLength']),
      pattern: compile(str(raw['items']['pattern'])),
    };
  }
  return undefined;
}

/** Calls `fn` for every field, depth first. */
export function forEachField(fields: readonly SchemaField[], fn: (f: SchemaField) => void): void {
  for (const f of fields) {
    fn(f);
    forEachField(f.children, fn);
  }
}

/** Initial values: the schema defaults, optional groups switched off. */
export function defaultValues(fields: readonly SchemaField[]): Record<string, string | boolean> {
  const out: Record<string, string | boolean> = {};
  forEachField(fields, (f) => {
    if (f.kind !== 'group' || f.optionalGroup) {
      out[f.path] = f.defaultValue;
    }
  });
  return out;
}

/** Splits a list field value into its trimmed, non-empty lines. */
export function listItems(value: string | boolean | undefined): string[] {
  return typeof value === 'string'
    ? value
        .split(/[\n,]/)
        .map((s) => s.trim())
        .filter((s) => s !== '')
    : [];
}

/** True if the group at `path` is active (not an optional group that is switched off). */
function active(field: SchemaField, values: SchemaValues): boolean {
  return !field.optionalGroup || values[field.path] === true;
}

/**
 * Builds the configuration object: empty strings and empty lists are left
 * out (the panel applies its defaults), switched-off optional groups and
 * empty groups too. `extra` is merged on top (e.g. `version`).
 */
export function buildConfig(
  fields: readonly SchemaField[],
  values: SchemaValues,
  extra: JsonObject = {},
): JsonObject {
  return { ...buildObject(fields, values), ...extra };
}

function buildObject(fields: readonly SchemaField[], values: SchemaValues): JsonObject {
  const out: JsonObject = {};
  for (const f of fields) {
    const v = values[f.path];
    switch (f.kind) {
      case 'group': {
        if (!active(f, values)) {
          break;
        }
        const child = buildObject(f.children, values);
        if (Object.keys(child).length > 0 || f.optionalGroup) {
          out[f.key] = child;
        }
        break;
      }
      case 'boolean':
        out[f.key] = v === true;
        break;
      case 'integer':
        if (typeof v === 'string' && v.trim() !== '') {
          out[f.key] = Number(v.trim());
        }
        break;
      case 'list': {
        const items = [...new Set(listItems(v))];
        if (items.length > 0) {
          out[f.key] = items;
        }
        break;
      }
      default:
        if (typeof v === 'string' && v.trim() !== '') {
          out[f.key] = v.trim();
        }
    }
  }
  return out;
}

/**
 * Fills form values from an existing configuration object (e.g. to show the
 * configuration of a cluster); unknown keys are ignored.
 */
export function valuesFromConfig(
  fields: readonly SchemaField[],
  config: JsonObject,
): Record<string, string | boolean> {
  const out = defaultValues(fields);
  const walk = (fs: readonly SchemaField[], obj: JsonObject) => {
    for (const f of fs) {
      const v = obj[f.key];
      if (v === undefined || v === null) {
        continue;
      }
      if (f.kind === 'group' && isObject(v)) {
        if (f.optionalGroup) {
          out[f.path] = true;
        }
        walk(f.children, v);
      } else if (f.kind === 'boolean') {
        out[f.path] = v === true;
      } else if (f.kind === 'list' && Array.isArray(v)) {
        out[f.path] = v.filter((x) => typeof x === 'string').join('\n');
      } else if (typeof v === 'string' || typeof v === 'number') {
        out[f.path] = String(v);
      }
    }
  };
  walk(fields, config);
  return out;
}

const F = TEXTE.k8sProvisioning.konfiguration.fehler;

/** Checks of known fields beyond the generic schema rules (mirroring kubedist). */
const KNOWN_CHECKS: Readonly<Record<string, (value: string) => string | undefined>> = {
  cluster_cidr: (v) => cidrMessage(checkCidr(v, 8, 22), 8, 22),
  service_cidr: (v) => cidrMessage(checkCidr(v, 12, 24), 12, 24),
  cluster_dns: (v) => (parseIp(v) ? undefined : F.keineIp),
  server_url: (v) => (isServerUrl(v) ? undefined : F.serverUrl),
  'etcd_snapshots.schedule': (v) => (isCron5(v) ? undefined : F.cron),
  'etcd_snapshots.s3.endpoint': (v) => (isEndpoint(v) ? undefined : F.endpoint),
};

/** Item checks of known list fields. */
const KNOWN_ITEM_CHECKS: Readonly<Record<string, (item: string) => string | undefined>> = {
  tls_sans: (item) => (isHostOrIp(item) ? undefined : F.hostOderIp(item)),
};

function cidrMessage(
  problem: ReturnType<typeof checkCidr>,
  min: number,
  max: number,
): string | undefined {
  switch (problem) {
    case 'invalid':
      return F.cidr;
    case 'hostBits':
      return F.hostBits;
    case 'prefixLength':
      return F.praefix(min, max);
    default:
      return undefined;
  }
}

/** Validates all active fields; returns the errors keyed by path. */
export function validateValues(fields: readonly SchemaField[], values: SchemaValues): SchemaErrors {
  const errors: Record<string, string> = {};
  const visit = (fs: readonly SchemaField[]) => {
    for (const f of fs) {
      if (f.kind === 'group') {
        if (active(f, values)) {
          visit(f.children);
        }
        continue;
      }
      const msg = fieldError(f, values[f.path]);
      if (msg) {
        errors[f.path] = msg;
      }
    }
  };
  visit(fields);
  crossChecks(values, errors);
  return errors;
}

function fieldError(f: SchemaField, raw: string | boolean | undefined): string | undefined {
  if (f.kind === 'boolean') {
    return undefined;
  }
  const value = typeof raw === 'string' ? raw.trim() : '';
  if (value === '') {
    return f.required ? F.pflicht : undefined;
  }
  switch (f.kind) {
    case 'enum':
      return f.options.some((o) => o.value === value) ? undefined : F.auswahl;
    case 'integer': {
      if (!/^-?\d+$/.test(value)) {
        return F.ganzzahl;
      }
      const n = Number(value);
      if (
        (f.minimum !== undefined && n < f.minimum) ||
        (f.maximum !== undefined && n > f.maximum)
      ) {
        return F.bereich(f.minimum ?? 0, f.maximum ?? Number.MAX_SAFE_INTEGER);
      }
      return undefined;
    }
    case 'list': {
      const items = listItems(value);
      if (f.maxItems !== undefined && items.length > f.maxItems) {
        return F.zuViele(f.maxItems);
      }
      for (const item of items) {
        if (f.maxLength !== undefined && item.length > f.maxLength) {
          return F.zuLang(f.maxLength);
        }
        if (f.pattern && !f.pattern.test(item)) {
          return F.format(item);
        }
        const msg = KNOWN_ITEM_CHECKS[f.path]?.(item);
        if (msg) {
          return msg;
        }
      }
      return undefined;
    }
    default: {
      if (f.maxLength !== undefined && value.length > f.maxLength) {
        return F.zuLang(f.maxLength);
      }
      const known = KNOWN_CHECKS[f.path]?.(value);
      if (known) {
        return known;
      }
      return f.pattern && !f.pattern.test(value) ? F.formatFeld : undefined;
    }
  }
}

/** Relations between fields: CIDRs must not overlap, cluster DNS inside the service network. */
function crossChecks(values: SchemaValues, errors: Record<string, string>): void {
  const text = (p: string) => (typeof values[p] === 'string' ? (values[p] as string).trim() : '');
  const pods = errors['cluster_cidr'] ? undefined : parseCidr(text('cluster_cidr'));
  const svcs = errors['service_cidr'] ? undefined : parseCidr(text('service_cidr'));
  if (pods && svcs && cidrOverlap(pods, svcs)) {
    errors['service_cidr'] = F.ueberlappung;
  }
  const dns = text('cluster_dns');
  if (dns && !errors['cluster_dns'] && svcs && !errors['service_cidr']) {
    const ip = parseIp(dns);
    if (ip && (!cidrContains(svcs, ip) || ip.value === svcs.ip.value)) {
      errors['cluster_dns'] = F.dnsAusserhalb;
    }
  }
}

/** True if `path` belongs to an optional group that is switched off. */
export function isInactive(
  fields: readonly SchemaField[],
  values: SchemaValues,
  path: string,
): boolean {
  let inactive = false;
  forEachField(fields, (f) => {
    if (
      f.kind === 'group' &&
      f.optionalGroup &&
      values[f.path] !== true &&
      path.startsWith(`${f.path}.`)
    ) {
      inactive = true;
    }
  });
  return inactive;
}
