import {
  applyEach,
  applyWhen,
  schema,
  validate,
  type Schema,
} from '@angular/forms/signals';
import type { ConfigItem } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import type { ClusterLimits } from './clusters-settings';
import {
  isClusterName,
  isPackageName,
  isSysctlKey,
  isSysctlValue,
  isTimeServer,
  normalizeSysctlKey,
  parseList,
  parseRoles,
} from './validation';
import { TEXTE } from '../../i18n/texte';

const E = TEXTE.cluster.elementDialog;

/**
 * Item kinds with a dedicated editor. Every other kind the panel reports
 * (ssh_keys and firewall come with later steps) is edited as raw JSON, so new
 * kinds work without a frontend change.
 */
export const EDITOR_KINDS = ['sysctl', 'ntp', 'packages'] as const;
export type EditorKind = (typeof EDITOR_KINDS)[number];

/** True if `kind` has a dedicated editor. */
export function hasEditor(kind: string): kind is EditorKind {
  return (EDITOR_KINDS as readonly string[]).includes(kind);
}

/** One row of the sysctl table. */
export interface SysctlRow {
  key: string;
  value: string;
}

/** One time server. */
export interface NtpRow {
  host: string;
}

/** Form model of the configuration item dialog; only the part of `kind` is sent. */
export interface ConfigItemModel {
  name: string;
  kind: string;
  /** Roles separated by commas; empty = all members. */
  roles: string;
  sysctl: SysctlRow[];
  ntpServers: NtpRow[];
  ntpRequireSync: boolean;
  /** Seconds as text; "0" = not checked. */
  ntpMaxOffset: string;
  /** Package names, one per line. */
  installed: string;
  absent: string;
  /** Spec of a kind without editor. */
  rawJson: string;
}

interface SysctlSpec {
  values?: Record<string, string>;
}
interface NtpSpec {
  servers?: string[];
  require_synchronized?: boolean;
  max_offset_seconds?: number;
}
interface PackagesSpec {
  installed?: string[];
  absent?: string[];
}

/** Parses a spec JSON object; `undefined` if it is not an object. */
export function parseSpec(specJson: string): Record<string, unknown> | undefined {
  try {
    const value: unknown = JSON.parse(specJson || '{}');
    return value !== null && typeof value === 'object' && !Array.isArray(value)
      ? (value as Record<string, unknown>)
      : undefined;
  } catch {
    return undefined;
  }
}

/** An empty model for a new item of `kind`. */
export function emptyItemModel(kind: string): ConfigItemModel {
  return {
    name: '',
    kind,
    roles: '',
    sysctl: kind === 'sysctl' ? [{ key: '', value: '' }] : [],
    ntpServers: kind === 'ntp' ? [{ host: '' }] : [],
    ntpRequireSync: kind === 'ntp',
    ntpMaxOffset: '0',
    installed: '',
    absent: '',
    rawJson: '{}',
  };
}

/** The model of an existing item. */
export function itemToModel(item: ConfigItem): ConfigItemModel {
  const model = {
    ...emptyItemModel(item.kind),
    name: item.name,
    roles: item.roles.join(', '),
    rawJson: item.specJson || '{}',
  };
  const spec = parseSpec(item.specJson) ?? {};
  switch (item.kind) {
    case 'sysctl': {
      const values = (spec as SysctlSpec).values ?? {};
      model.sysctl = Object.entries(values).map(([key, value]) => ({ key, value: String(value) }));
      break;
    }
    case 'ntp': {
      const s = spec as NtpSpec;
      model.ntpServers = (s.servers ?? []).map((host) => ({ host }));
      model.ntpRequireSync = s.require_synchronized === true;
      model.ntpMaxOffset = String(s.max_offset_seconds ?? 0);
      break;
    }
    case 'packages': {
      const s = spec as PackagesSpec;
      model.installed = (s.installed ?? []).join('\n');
      model.absent = (s.absent ?? []).join('\n');
      break;
    }
  }
  return model;
}

/** The spec JSON of a valid model, in the form the panel expects. */
export function modelToSpecJson(model: ConfigItemModel): string {
  switch (model.kind) {
    case 'sysctl': {
      const values: Record<string, string> = {};
      for (const row of model.sysctl) {
        values[normalizeSysctlKey(row.key)] = row.value.trim();
      }
      return JSON.stringify({ values });
    }
    case 'ntp':
      return JSON.stringify({
        servers: model.ntpServers.map((r) => r.host.trim()).filter((h) => h !== ''),
        require_synchronized: model.ntpRequireSync,
        max_offset_seconds: Number(model.ntpMaxOffset.trim().replace(',', '.') || '0'),
      });
    case 'packages':
      return JSON.stringify({
        installed: parseList(model.installed),
        absent: parseList(model.absent),
      });
    default:
      return JSON.stringify(parseSpec(model.rawJson) ?? {});
  }
}

/** Human readable name of a kind. */
export function kindLabel(kind: string): string {
  return TEXTE.cluster.arten[kind] ?? kind;
}

/** Short summary of an item's content for the table. */
export function specSummary(kind: string, specJson: string): string {
  const I = TEXTE.cluster.inhalt;
  const spec = parseSpec(specJson);
  if (!spec) {
    return I.ungueltig;
  }
  switch (kind) {
    case 'sysctl':
      return I.sysctl(Object.keys((spec as SysctlSpec).values ?? {}).length);
    case 'ntp': {
      const s = spec as NtpSpec;
      return I.ntp((s.servers ?? []).length, s.require_synchronized === true);
    }
    case 'packages': {
      const s = spec as PackagesSpec;
      return I.packages((s.installed ?? []).length, (s.absent ?? []).length);
    }
    default:
      return I.unbekannt;
  }
}

/** First duplicate in `values`, or `undefined`. */
export function firstDuplicate(values: readonly string[]): string | undefined {
  const seen = new Set<string>();
  for (const v of values) {
    if (seen.has(v)) {
      return v;
    }
    seen.add(v);
  }
  return undefined;
}

type Check = string | undefined;
const err = (kind: string, message: Check) => (message ? { kind, message } : undefined);

/** Error of the sysctl table as a whole. */
export function sysctlListError(rows: readonly SysctlRow[], limits: ClusterLimits): Check {
  if (rows.length === 0) {
    return E.mindestensEinParameter;
  }
  if (rows.length > limits.sysctlKeysMax) {
    return E.zuVieleParameter(limits.sysctlKeysMax);
  }
  const duplicate = firstDuplicate(rows.map((r) => normalizeSysctlKey(r.key)).filter((k) => k));
  return duplicate ? E.schluesselDoppelt(duplicate) : undefined;
}

/** Error of the NTP part as a whole. */
export function ntpError(model: ConfigItemModel, limits: ClusterLimits): Check {
  const hosts = model.ntpServers.map((r) => r.host.trim().toLowerCase()).filter((h) => h);
  if (hosts.length > limits.ntpServersMax) {
    return E.zuVieleServer(limits.ntpServersMax);
  }
  const duplicate = firstDuplicate(hosts);
  if (duplicate) {
    return E.serverDoppelt(duplicate);
  }
  const offset = Number(model.ntpMaxOffset.trim().replace(',', '.') || '0');
  if (hosts.length === 0 && !model.ntpRequireSync && offset === 0) {
    return E.ntpLeer;
  }
  return undefined;
}

/** Error of the maximum clock offset. */
export function offsetError(text: string, max: number): Check {
  const value = text.trim().replace(',', '.');
  if (value === '') {
    return undefined;
  }
  const n = Number(value);
  return /^\d+(\.\d+)?$/.test(value) && n >= 0 && n <= max ? undefined : E.abweichungUngueltig(max);
}

/** Error of one package list. */
export function packageListError(text: string): Check {
  const invalid = parseList(text).find((n) => !isPackageName(n));
  return invalid === undefined ? undefined : E.paketUngueltig(invalid);
}

/** Error of both package lists together. */
export function packagesError(model: ConfigItemModel, limits: ClusterLimits): Check {
  const all = [...parseList(model.installed), ...parseList(model.absent)];
  if (all.length === 0) {
    return E.paketeLeer;
  }
  if (all.length > limits.packagesMax) {
    return E.zuVielePakete(limits.packagesMax);
  }
  const duplicate = firstDuplicate(all);
  return duplicate ? E.paketDoppelt(duplicate) : undefined;
}

/** Error of the raw JSON spec. */
export function rawSpecError(text: string, limits: ClusterLimits): Check {
  if (!parseSpec(text)) {
    return E.jsonUngueltig;
  }
  return new TextEncoder().encode(text).length > limits.specMaxBytes
    ? E.zuGross(limits.specMaxBytes)
    : undefined;
}

/** Error of the roles text. */
export function rolesError(text: string, max: number): Check {
  const result = parseRoles(text, max);
  if (result.ok) {
    return undefined;
  }
  return result.tooMany ? TEXTE.cluster.zuVieleRollen(max) : TEXTE.cluster.rolleUngueltig(result.invalid ?? '');
}

/** Validation of the configuration item dialog; only the part of the chosen kind counts. */
export function configItemSchema(limits: ClusterLimits): Schema<ConfigItemModel> {
  return schema<ConfigItemModel>((p) => {
    validate(p.name, ({ value }) => {
      const v = value().trim();
      if (v === '') {
        return err('required', E.nameFehlt);
      }
      return v.length > limits.itemNameMaxLength
        ? err('maxLength', TEXTE.cluster.dialog.zuLang(limits.itemNameMaxLength))
        : err('pattern', isClusterName(v, limits.itemNameMaxLength) ? undefined : TEXTE.cluster.dialog.nameFormat);
    });
    validate(p.roles, ({ value }) => err('roles', rolesError(value(), limits.rolesPerMember)));

    applyWhen(p.sysctl, ({ valueOf }) => valueOf(p.kind) === 'sysctl', (rows) => {
      applyEach(rows, (row) => {
        validate(row.key, ({ value }) =>
          value().trim() === ''
            ? err('required', E.schluesselFehlt)
            : err('pattern', isSysctlKey(value()) ? undefined : E.schluesselFormat),
        );
        validate(row.value, ({ value }) =>
          err('value', isSysctlValue(value(), limits.sysctlValueMaxLength) ? undefined : E.wertUngueltig),
        );
      });
      validate(rows, ({ value }) => err('list', sysctlListError(value(), limits)));
    });

    applyWhen(p.ntpServers, ({ valueOf }) => valueOf(p.kind) === 'ntp', (rows) => {
      applyEach(rows, (row) => {
        validate(row.host, ({ value }) =>
          err('host', value().trim() === '' || isTimeServer(value()) ? undefined : E.serverUngueltig),
        );
      });
    });
    validate(p.ntpMaxOffset, ({ value, valueOf }) =>
      valueOf(p.kind) === 'ntp'
        ? err('offset', offsetError(value(), limits.ntpMaxOffsetSeconds))
        : undefined,
    );
    validate(p.ntpRequireSync, ({ valueOf }) =>
      valueOf(p.kind) === 'ntp'
        ? err('ntp', ntpError(
            {
              ...emptyItemModel('ntp'),
              ntpServers: valueOf(p.ntpServers),
              ntpRequireSync: valueOf(p.ntpRequireSync),
              ntpMaxOffset: valueOf(p.ntpMaxOffset),
            },
            limits,
          ))
        : undefined,
    );

    validate(p.installed, ({ value, valueOf }) =>
      valueOf(p.kind) === 'packages' ? err('package', packageListError(value())) : undefined,
    );
    validate(p.absent, ({ value, valueOf }) => {
      if (valueOf(p.kind) !== 'packages') {
        return undefined;
      }
      return err(
        'package',
        packageListError(value()) ??
          packagesError(
            { ...emptyItemModel('packages'), installed: valueOf(p.installed), absent: value() },
            limits,
          ),
      );
    });

    validate(p.rawJson, ({ value, valueOf }) =>
      hasEditor(valueOf(p.kind)) ? undefined : err('json', rawSpecError(value(), limits)),
    );
  });
}
