import type { ZBadgeStatus, ZSort, ZSpecItem } from 'zenit-ui';
import {
  UpgradeStatus,
  type PackageUpdate,
  type ServerUpdates,
  type UpgradeSummary,
} from '../../../gen/zenitdeck/api/v1/updates_pb';
import { formatDateTime, formatRelative, toDate } from '../../core/format';
import { TEXTE } from '../../i18n/texte';

/** One row of the update table. */
export interface UpdateRow {
  /** Unique key: `name` or `name:arch` when the name occurs for several architectures. */
  readonly key: string;
  /** Name sent with INSTALL_MODE_NAMES (same as `key`). */
  readonly installName: string;
  readonly name: string;
  readonly arch: string;
  readonly current: string;
  readonly candidate: string;
  /** "1.2 → 1.3". */
  readonly versionText: string;
  /** Accessible version text, "von 1.2 auf 1.3". */
  readonly versionLabel: string;
  readonly origin: string;
  readonly security: boolean;
  /** Severity as reported, empty if unknown. */
  readonly severity: string;
  readonly severityStatus: ZBadgeStatus;
}

/** View filter of the update table. */
export type UpdateFilter = 'all' | 'security';

const SEVERITY_STATUS: Readonly<Record<string, ZBadgeStatus>> = {
  critical: 'danger',
  urgent: 'danger',
  important: 'danger',
  high: 'danger',
  moderate: 'warning',
  medium: 'warning',
  low: 'info',
  negligible: 'neutral',
  unimportant: 'neutral',
};

/** Badge colour of a distribution severity ("Critical", "moderate", ...). */
export function severityStatus(severity: string): ZBadgeStatus {
  return SEVERITY_STATUS[severity.trim().toLowerCase()] ?? 'neutral';
}

/** Rank for sorting by severity: higher is more urgent. */
function severityRank(row: UpdateRow): number {
  const rank: Record<ZBadgeStatus, number> = {
    danger: 3,
    warning: 2,
    info: 1,
    neutral: 0,
    success: 0,
  };
  return (row.security ? 10 : 0) + rank[row.severityStatus];
}

/**
 * Turns the package list into table rows. A name that occurs for several
 * architectures gets `name:arch` as key and install name, so a selection stays
 * unambiguous.
 */
export function toUpdateRows(updates: readonly PackageUpdate[]): UpdateRow[] {
  const counts = new Map<string, number>();
  for (const u of updates) {
    counts.set(u.name, (counts.get(u.name) ?? 0) + 1);
  }
  return updates.map((u) => {
    const key = (counts.get(u.name) ?? 0) > 1 && u.arch ? `${u.name}:${u.arch}` : u.name;
    const current = u.currentVersion || '–';
    const candidate = u.newVersion || '–';
    return {
      key,
      installName: key,
      name: u.name,
      arch: u.arch,
      current,
      candidate,
      versionText: TEXTE.updates.versionWechsel(current, candidate),
      versionLabel: TEXTE.updates.versionWechselLabel(current, candidate),
      origin: u.origin,
      security: u.security,
      severity: u.severity,
      severityStatus: severityStatus(u.severity),
    };
  });
}

/** Filters rows by view and a case-insensitive search in name and origin. */
export function filterUpdateRows(
  rows: readonly UpdateRow[],
  filter: UpdateFilter,
  search: string,
): UpdateRow[] {
  const needle = search.trim().toLowerCase();
  return rows.filter(
    (row) =>
      (filter === 'all' || row.security) &&
      (needle === '' ||
        row.name.toLowerCase().includes(needle) ||
        row.origin.toLowerCase().includes(needle)),
  );
}

const collator = new Intl.Collator('de', { numeric: true, sensitivity: 'base' });

/**
 * Sorts rows by the table sort; without one security updates come first
 * (most severe first), then by name.
 */
export function sortUpdateRows(rows: readonly UpdateRow[], sort: ZSort | null): UpdateRow[] {
  const byName = (a: UpdateRow, b: UpdateRow) => collator.compare(a.key, b.key);
  if (!sort) {
    return [...rows].sort((a, b) => severityRank(b) - severityRank(a) || byName(a, b));
  }
  const dir = sort.direction === 'desc' ? -1 : 1;
  const primary: (a: UpdateRow, b: UpdateRow) => number =
    sort.key === 'origin'
      ? (a, b) => collator.compare(a.origin, b.origin)
      : sort.key === 'security'
        ? (a, b) => severityRank(a) - severityRank(b)
        : sort.key === 'version'
          ? (a, b) => collator.compare(a.candidate, b.candidate)
          : byName;
  return [...rows].sort((a, b) => dir * primary(a, b) || byName(a, b));
}

/** Keeps only selected keys that still exist in `rows`. */
export function pruneSelection(
  selection: ReadonlySet<string>,
  rows: readonly UpdateRow[],
): Set<string> {
  const keys = new Set(rows.map((r) => r.key));
  return new Set([...selection].filter((k) => keys.has(k)));
}

/** State of a "select all visible" checkbox. */
export function selectAllState(
  selection: ReadonlySet<string>,
  visible: readonly UpdateRow[],
): { checked: boolean; indeterminate: boolean } {
  const chosen = visible.filter((r) => selection.has(r.key)).length;
  return {
    checked: visible.length > 0 && chosen === visible.length,
    indeterminate: chosen > 0 && chosen < visible.length,
  };
}

/** "Stand: 07.12.2026, 12:00 (vor 5 Minuten)" or the "never refreshed" text. */
export function refreshedText(state: ServerUpdates | undefined, now: Date, locale: string): string {
  const at = toDate(state?.refreshedAt);
  return at
    ? TEXTE.updates.zuletztAktualisiert(formatDateTime(at, locale), formatRelative(at, now, locale))
    : TEXTE.updates.nieAktualisiert;
}

/** Text and colour of the result of the last installation. */
export function upgradeStatusView(status: UpgradeStatus): { text: string; badge: ZBadgeStatus } {
  const S = TEXTE.updates.upgradeStatus;
  switch (status) {
    case UpgradeStatus.SUCCEEDED:
      return { text: S.erfolgreich, badge: 'success' };
    case UpgradeStatus.FAILED:
      return { text: S.fehlgeschlagen, badge: 'danger' };
    case UpgradeStatus.CANCELED:
      return { text: S.abgebrochen, badge: 'warning' };
    default:
      return { text: S.unbekannt, badge: 'neutral' };
  }
}

/** Facts of the last installation for a spec list (without the status, shown as badge). */
export function lastUpgradeItems(summary: UpgradeSummary, locale: string): ZSpecItem[] {
  const L = TEXTE.updates.letzteInstallation;
  const items: ZSpecItem[] = [];
  const started = toDate(summary.startedAt);
  const finished = toDate(summary.finishedAt);
  if (started) {
    items.push({ term: L.gestartet, value: formatDateTime(started, locale) });
  }
  if (finished) {
    items.push({ term: L.beendet, value: formatDateTime(finished, locale) });
  }
  items.push({
    term: L.pakete,
    value: String(summary.upgradedCount),
    note: summary.upgraded.length > 0 ? summary.upgraded.join(', ') : undefined,
    mono: true,
  });
  if (summary.failed.length > 0) {
    items.push({ term: L.fehlgeschlagen, value: summary.failed.join(', '), mono: true });
  }
  items.push({
    term: L.neustart,
    value: summary.rebooted
      ? L.neugestartet
      : summary.rebootRequired
        ? L.neustartOffen
        : L.neustartNein,
  });
  if (summary.requestedBy) {
    items.push({ term: L.angefordert, value: summary.requestedBy });
  }
  if (summary.error) {
    items.push({ term: L.fehler, value: summary.error, mono: true });
  }
  return items;
}

/** Converts a `Date` to the value of an `<input type="datetime-local">` (local time, minutes). */
export function toLocalInputValue(date: Date): string {
  const pad = (n: number) => String(n).padStart(2, '0');
  return (
    `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}` +
    `T${pad(date.getHours())}:${pad(date.getMinutes())}`
  );
}

/** Parses the value of an `<input type="datetime-local">` as local time; `undefined` if invalid. */
export function fromLocalInputValue(value: string): Date | undefined {
  const m = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})(?::(\d{2}))?$/.exec(value);
  if (!m) {
    return undefined;
  }
  const [year, month, day, hour, minute, second] = m.slice(1).map((v) => Number(v ?? 0));
  const date = new Date(year, month - 1, day, hour, minute, second);
  // Reject overflow such as 2026-02-31.
  return date.getMonth() === month - 1 && date.getDate() === day ? date : undefined;
}

/** Validation result of a scheduled start time; `undefined` if valid. */
export function scheduleError(
  value: string,
  now: Date,
  limits: { minLeadMinutes: number; maxAheadDays: number },
): string | undefined {
  const D = TEXTE.updates.installDialog;
  if (value.trim() === '') {
    return D.startzeitFehlt;
  }
  const date = fromLocalInputValue(value);
  if (!date) {
    return D.startzeitFehlt;
  }
  if (date.getTime() < now.getTime() + limits.minLeadMinutes * 60_000) {
    return D.startzeitVergangen(limits.minLeadMinutes);
  }
  if (date.getTime() > now.getTime() + limits.maxAheadDays * 86_400_000) {
    return D.startzeitZuWeit(limits.maxAheadDays);
  }
  return undefined;
}
