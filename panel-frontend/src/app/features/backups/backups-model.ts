import type { ZBadgeStatus } from 'zenit-ui';
import {
  BackupDatabaseType,
  BackupRunKind,
  BackupRunStatus,
  type BackupJob,
  type BackupRun,
  type BackupSourceSpec,
} from '../../../gen/zenitdeck/api/v1/backups_pb';
import type { JobSpecInit } from './backups-api';
import type { BackupsSettings, RetentionSettings, SchedulePreset } from './backups-settings';
import { TEXTE } from '../../i18n/texte';

const E = TEXTE.backups.editor.ungueltig;

// ------------------------------------------------------------------ cron

const CRON_MACROS = new Set([
  '@hourly',
  '@daily',
  '@midnight',
  '@weekly',
  '@monthly',
  '@yearly',
  '@annually',
]);
const CRON_RANGES: readonly [number, number][] = [
  [0, 59],
  [0, 23],
  [1, 31],
  [1, 12],
  [0, 7],
];
const CRON_NAMES: readonly (readonly string[] | undefined)[] = [
  undefined,
  undefined,
  undefined,
  ['jan', 'feb', 'mar', 'apr', 'may', 'jun', 'jul', 'aug', 'sep', 'oct', 'nov', 'dec'],
  ['sun', 'mon', 'tue', 'wed', 'thu', 'fri', 'sat'],
];

function cronValue(s: string, field: number): number {
  const names = CRON_NAMES[field];
  const i = names?.indexOf(s.toLowerCase()) ?? -1;
  if (i >= 0) {
    return field === 3 ? i + 1 : i;
  }
  return /^\d+$/.test(s) ? Number(s) : NaN;
}

/**
 * Checks a five field cron expression ("minute hour day month weekday") the
 * way the panel parses it (numbers, names, ranges, lists, steps, macros).
 * Empty = manual only, which is valid. The panel validates again and also
 * enforces the minimum interval.
 */
export function isValidCron(expr: string): boolean {
  const e = expr.trim();
  if (e === '' || CRON_MACROS.has(e.toLowerCase())) {
    return true;
  }
  const fields = e.split(/\s+/);
  if (fields.length !== 5 || e.length > 128) {
    return false;
  }
  return fields.every((f, i) => {
    const [lo, hi] = CRON_RANGES[i];
    return f.split(',').every((part) => {
      const [range, step, extra] = part.split('/');
      if (
        extra !== undefined ||
        (step !== undefined && !/^\d+$/.test(step)) ||
        Number(step) === 0
      ) {
        return false;
      }
      if (range === '*' || range === '?') {
        return true;
      }
      const [a, b, more] = range.split('-');
      if (more !== undefined) {
        return false;
      }
      const x = cronValue(a, i);
      const y = b === undefined ? x : cronValue(b, i);
      return !Number.isNaN(x) && !Number.isNaN(y) && x >= lo && y <= hi && x <= y;
    });
  });
}

/** The preset key of an expression, or "eigen" for a custom one. */
export function presetKey(expr: string, presets: readonly SchedulePreset[]): string {
  return presets.find((p) => p.cron === expr.trim())?.key ?? 'eigen';
}

/** Display text of a schedule: the preset label or the expression itself. */
export function scheduleText(expr: string, presets: readonly SchedulePreset[]): string {
  const key = presetKey(expr, presets);
  return key === 'eigen' ? expr : (TEXTE.backups.zeitplan.presets[key] ?? expr);
}

// ------------------------------------------------------------- run views

const RUN_STATUS: Record<number, { key: string; badge: ZBadgeStatus }> = {
  [BackupRunStatus.QUEUED]: { key: 'queued', badge: 'neutral' },
  [BackupRunStatus.RUNNING]: { key: 'running', badge: 'info' },
  [BackupRunStatus.SUCCEEDED]: { key: 'succeeded', badge: 'success' },
  [BackupRunStatus.FAILED]: { key: 'failed', badge: 'danger' },
  [BackupRunStatus.CANCELED]: { key: 'canceled', badge: 'warning' },
};

/** Text and badge of a run status. */
export function runStatusView(status: BackupRunStatus): { text: string; badge: ZBadgeStatus } {
  const s = RUN_STATUS[status];
  return s
    ? { text: TEXTE.backups.verlauf.status[s.key] ?? s.key, badge: s.badge }
    : { text: TEXTE.backups.unbekannt, badge: 'neutral' };
}

const RUN_KINDS: Record<number, string> = {
  [BackupRunKind.BACKUP]: 'backup',
  [BackupRunKind.RESTORE]: 'restore',
  [BackupRunKind.RESTORE_TEST]: 'restore_test',
};

/** German name of a run kind. */
export function runKindText(kind: BackupRunKind): string {
  return TEXTE.backups.verlauf.arten[RUN_KINDS[kind] ?? ''] ?? TEXTE.backups.unbekannt;
}

/** True while a run is queued or running. */
export function isActive(run: BackupRun | undefined): boolean {
  return run?.status === BackupRunStatus.QUEUED || run?.status === BackupRunStatus.RUNNING;
}

/** "Server web-01" or "Cluster shop (Rolle db)". */
export function scopeText(job: BackupJob): string {
  return job.clusterId
    ? TEXTE.backups.jobs.cluster(job.clusterName || job.clusterId, job.clusterRole)
    : job.serverName || job.serverId;
}

/** Shortens a snapshot id for tables (UUIDs: first block, restic: 8 hex). */
export function shortSnapshot(id: string): string {
  return id.length > 8 ? id.slice(0, 8) : id;
}

// --------------------------------------------------------------- sources

/** One editable source row of the job editor. */
export interface SourceRow {
  /** Stable key for @for tracking. */
  readonly key: number;
  kind: 'directory' | 'database';
  label: string;
  /** Directory. */
  path: string;
  include: string;
  exclude: string;
  /** Database. */
  dbType: 'postgres' | 'mysql' | 'mariadb';
  dbName: string;
  host: string;
  port: string;
  username: string;
  /** New password; empty keeps the stored one. */
  password: string;
  hasPassword: boolean;
}

let rowKey = 0;

/** A new, empty source row. */
export function newSourceRow(kind: SourceRow['kind']): SourceRow {
  return {
    key: ++rowKey,
    kind,
    label: '',
    path: '',
    include: '',
    exclude: '',
    dbType: 'postgres',
    dbName: '',
    host: '',
    port: '',
    username: '',
    password: '',
    hasPassword: false,
  };
}

const DB_TYPES: Record<string, BackupDatabaseType> = {
  postgres: BackupDatabaseType.POSTGRES,
  mysql: BackupDatabaseType.MYSQL,
  mariadb: BackupDatabaseType.MARIADB,
};

function dbTypeName(t: BackupDatabaseType): SourceRow['dbType'] {
  return t === BackupDatabaseType.MYSQL
    ? 'mysql'
    : t === BackupDatabaseType.MARIADB
      ? 'mariadb'
      : 'postgres';
}

/** Rows of the stored sources of a job (passwords are never sent back). */
export function rowsFromSources(sources: readonly BackupSourceSpec[]): SourceRow[] {
  return sources.map((s) => {
    const row = newSourceRow(s.source.case === 'database' ? 'database' : 'directory');
    row.label = s.label;
    if (s.source.case === 'directory') {
      row.path = s.source.value.path;
      row.include = s.source.value.include.join('\n');
      row.exclude = s.source.value.exclude.join('\n');
    } else if (s.source.case === 'database') {
      const d = s.source.value;
      row.dbType = dbTypeName(d.type);
      row.dbName = d.name;
      row.host = d.host;
      row.port = d.port ? String(d.port) : '';
      row.username = d.username;
      row.hasPassword = d.hasPassword;
    }
    return row;
  });
}

/** Splits the glob textarea into masks (one per line, blank lines ignored). */
export function patternLines(text: string): string[] {
  return text
    .split('\n')
    .map((l) => l.trim())
    .filter((l) => l !== '');
}

/** The label proposed for a row ("dir:/srv/app", "postgres:app"). */
export function defaultLabel(row: SourceRow): string {
  return row.kind === 'directory' ? `dir:${row.path}` : `${row.dbType}:${row.dbName}`;
}

/** The effective label (explicit or proposed). */
export function effectiveLabel(row: SourceRow): string {
  return row.label.trim() || defaultLabel(row);
}

/** True when the text contains an ASCII control character (U+0000–U+001F). */
function hasControlChar(text: string): boolean {
  for (let i = 0; i < text.length; i++) {
    if (text.charCodeAt(i) < 0x20) {
      return true;
    }
  }
  return false;
}

function isCleanAbsPath(p: string): boolean {
  if (!p.startsWith('/') || p === '/' || p.includes(',') || hasControlChar(p) || p.length > 4096) {
    return false;
  }
  if (p.endsWith('/') || p.includes('//')) {
    return false;
  }
  return !p.split('/').some((seg) => seg === '.' || seg === '..');
}

/** Validates a glob mask (relative, no "..", no "**"). */
export function isValidPattern(p: string): boolean {
  return (
    p !== '' &&
    p.length <= 256 &&
    !p.startsWith('/') &&
    !p.includes('**') &&
    !hasControlChar(p) &&
    !p.split('/').some((seg) => seg === '.' || seg === '..')
  );
}

/** Validates an absolute target path (clean, not "/"). */
export function isValidTargetPath(p: string): boolean {
  return isCleanAbsPath(p);
}

const HOST_RE =
  /^(?:[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$|^[0-9a-fA-F:.]+$/;

/** Validates one row; returns a German error or ''. */
export function sourceRowError(row: SourceRow, settings: BackupsSettings): string {
  if (!new RegExp(settings.labelPattern).test(effectiveLabel(row))) {
    return E.bezeichnung;
  }
  if (row.kind === 'directory') {
    if (!isCleanAbsPath(row.path)) {
      return E.pfad;
    }
    const masks = [...patternLines(row.include), ...patternLines(row.exclude)];
    if (masks.length > settings.maxPatterns) {
      return E.zuVieleMasken(settings.maxPatterns);
    }
    const bad = masks.find((m) => !isValidPattern(m));
    return bad === undefined ? '' : E.maske(bad);
  }
  if (!new RegExp(settings.dbNamePattern).test(row.dbName)) {
    return E.datenbank;
  }
  if (row.host !== '' && !HOST_RE.test(row.host)) {
    return E.host;
  }
  if (
    row.port !== '' &&
    !(/^\d{1,5}$/.test(row.port) && Number(row.port) >= 1 && Number(row.port) <= 65535)
  ) {
    return E.port;
  }
  if (row.username !== '' && !new RegExp(settings.dbUserPattern).test(row.username)) {
    return E.benutzer;
  }
  return '';
}

/** Validates all rows (count and unique labels); returns a German error or ''. */
export function sourcesError(rows: readonly SourceRow[], settings: BackupsSettings): string {
  if (rows.length === 0) {
    return E.quellen;
  }
  if (rows.length > settings.maxSources) {
    return E.zuVieleQuellen(settings.maxSources);
  }
  const labels = rows.map(effectiveLabel);
  if (new Set(labels).size !== labels.length) {
    return E.bezeichnung;
  }
  return rows.map((r) => sourceRowError(r, settings)).find((e) => e !== '') ?? '';
}

/** Converts the rows to BackupSourceSpec init objects. */
export function rowsToSpecs(rows: readonly SourceRow[]): NonNullable<JobSpecInit['sources']> {
  return rows.map((r) =>
    r.kind === 'directory'
      ? {
          label: effectiveLabel(r),
          source: {
            case: 'directory' as const,
            value: {
              path: r.path,
              include: patternLines(r.include),
              exclude: patternLines(r.exclude),
            },
          },
        }
      : {
          label: effectiveLabel(r),
          source: {
            case: 'database' as const,
            value: {
              type: DB_TYPES[r.dbType],
              name: r.dbName,
              host: r.host.trim(),
              port: r.port ? Number(r.port) : 0,
              username: r.username.trim(),
              password: r.password,
            },
          },
        },
  );
}

/** Validates retention values; returns a German error or ''. */
export function retentionError(r: RetentionSettings, max: number): string {
  const ok = Object.values(r).every((v) => Number.isInteger(v) && v >= 0 && v <= max);
  return ok ? '' : E.aufbewahrung(max);
}

/** Short retention summary ("7 letzte, 4 wöchentlich"). */
export function retentionText(r: Partial<RetentionSettings> | undefined): string {
  if (!r) {
    return '';
  }
  const B = TEXTE.backups.editor.behalten;
  return (Object.keys(B) as (keyof RetentionSettings)[])
    .filter((k) => (r[k] ?? 0) > 0)
    .map((k) => `${r[k]} ${B[k].toLowerCase()}`)
    .join(', ');
}

// --------------------------------------------------------------- restore

/** Proposed restore directory: <root>/<job>-<snapshot prefix>. */
export function defaultRestorePath(root: string, jobName: string, snapshotId: string): string {
  return `${root.replace(/\/+$/, '')}/${jobName}-${shortSnapshot(snapshotId)}`;
}

/** Splits a comma separated list (trimmed, empty entries dropped). */
export function commaList(text: string): string[] {
  return text
    .split(',')
    .map((s) => s.trim())
    .filter((s) => s !== '');
}

/** Parses "a=b, c=d" into a map; undefined when an entry is malformed. */
export function parseMapping(text: string): Record<string, string> | undefined {
  const out: Record<string, string> = {};
  for (const entry of commaList(text)) {
    const [k, v, extra] = entry.split('=').map((s) => s.trim());
    if (!k || !v || extra !== undefined) {
      return undefined;
    }
    out[k] = v;
  }
  return out;
}
