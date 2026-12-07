import type { ZBadgeStatus } from 'zenit-ui';
import {
  AlertEventType,
  AlertMetric,
  AlertSeverity,
  AlertState,
  type Alert,
  type AlertEvent,
  type AlertRule,
  type AlertSilence,
} from '../../../gen/zenitdeck/api/v1/alerts_pb';
import {
  formatDateTime,
  formatLoad,
  formatPercent,
  formatRate,
  formatRelative,
  toDate,
} from '../../core/format';
import { TEXTE } from '../../i18n/texte';

/** Badge of a severity: colour plus written-out word. */
export interface SeverityView {
  readonly badge: ZBadgeStatus;
  readonly text: string;
  /** Higher is more severe; for sorting. */
  readonly rank: number;
}

/** Maps a severity to its badge. */
export function severityView(severity: AlertSeverity): SeverityView {
  switch (severity) {
    case AlertSeverity.CRITICAL:
      return { badge: 'danger', text: TEXTE.alarme.schwere.critical, rank: 3 };
    case AlertSeverity.WARNING:
      return { badge: 'warning', text: TEXTE.alarme.schwere.warning, rank: 2 };
    case AlertSeverity.INFO:
      return { badge: 'info', text: TEXTE.alarme.schwere.info, rank: 1 };
    default:
      return { badge: 'neutral', text: TEXTE.alarme.schwere.unbekannt, rank: 0 };
  }
}

/** Open and recently resolved alerts as the alert page shows them. */
export interface AlertLists {
  /** Firing alerts, most severe first, then newest first. */
  readonly open: readonly Alert[];
  /** Resolved alerts, most recently resolved first. */
  readonly resolved: readonly Alert[];
}

export const EMPTY_LISTS: AlertLists = { open: [], resolved: [] };

function millis(alert: Alert, field: 'firingAt' | 'startedAt' | 'resolvedAt'): number {
  return toDate(alert[field])?.getTime() ?? 0;
}

/** Moment an alert began firing (falls back to its start). */
export function firingSince(alert: Alert): Date | undefined {
  return toDate(alert.firingAt) ?? toDate(alert.startedAt);
}

/** Sorts open alerts: severity descending, then firing time descending, then id. */
export function sortOpen(alerts: readonly Alert[]): Alert[] {
  return [...alerts].sort(
    (a, b) =>
      severityView(b.severity).rank - severityView(a.severity).rank ||
      (firingSince(b)?.getTime() ?? 0) - (firingSince(a)?.getTime() ?? 0) ||
      a.id.localeCompare(b.id),
  );
}

/** Sorts resolved alerts by resolution time, newest first, and caps the list. */
export function sortResolved(alerts: readonly Alert[], limit: number): Alert[] {
  return [...alerts]
    .sort((a, b) => millis(b, 'resolvedAt') - millis(a, 'resolvedAt') || a.id.localeCompare(b.id))
    .slice(0, limit);
}

/** Builds the lists from a ListAlerts snapshot (pending alerts are not shown). */
export function listsFromSnapshot(
  open: readonly Alert[],
  resolved: readonly Alert[],
  resolvedLimit: number,
): AlertLists {
  return {
    open: sortOpen(open.filter((a) => a.state === AlertState.FIRING)),
    resolved: sortResolved(
      resolved.filter((a) => a.state === AlertState.RESOLVED),
      resolvedLimit,
    ),
  };
}

function without(list: readonly Alert[], id: string): Alert[] {
  return list.filter((a) => a.id !== id);
}

function replaced(list: readonly Alert[], alert: Alert): Alert[] | undefined {
  const index = list.findIndex((a) => a.id === alert.id);
  if (index < 0) {
    return undefined;
  }
  const next = [...list];
  next[index] = alert;
  return next;
}

/**
 * Applies one WatchAlerts event to the lists and returns the new lists
 * (or the same object when nothing changed):
 * firing adds or updates an open alert, resolved moves it to the resolved
 * list, cleared drops a pending one, acknowledged updates it in place.
 */
export function applyEvent(
  lists: AlertLists,
  event: AlertEvent,
  resolvedLimit: number,
): AlertLists {
  const alert = event.alert;
  if (!alert) {
    return lists;
  }
  switch (event.type) {
    case AlertEventType.FIRING:
      return {
        open: sortOpen([...without(lists.open, alert.id), alert]),
        resolved: without(lists.resolved, alert.id),
      };
    case AlertEventType.RESOLVED:
      return {
        open: without(lists.open, alert.id),
        resolved: sortResolved([...without(lists.resolved, alert.id), alert], resolvedLimit),
      };
    case AlertEventType.CLEARED:
      return lists.open.some((a) => a.id === alert.id)
        ? { ...lists, open: without(lists.open, alert.id) }
        : lists;
    case AlertEventType.ACKNOWLEDGED:
      return upsertAlert(lists, alert, resolvedLimit);
    default:
      return lists;
  }
}

/** Puts an alert returned by an API call (e.g. after acknowledging) into the right list. */
export function upsertAlert(lists: AlertLists, alert: Alert, resolvedLimit: number): AlertLists {
  if (alert.state === AlertState.FIRING) {
    const open = replaced(lists.open, alert);
    return { ...lists, open: open ?? sortOpen([...lists.open, alert]) };
  }
  if (alert.state === AlertState.RESOLVED) {
    const resolved = replaced(lists.resolved, alert);
    return {
      open: without(lists.open, alert.id),
      resolved: resolved ?? sortResolved([...lists.resolved, alert], resolvedLimit),
    };
  }
  return lists;
}

/** Number of firing critical alerts (the header badge). */
export function criticalCount(open: readonly Alert[]): number {
  return open.filter((a) => a.state === AlertState.FIRING && a.severity === AlertSeverity.CRITICAL)
    .length;
}

/** The active silence that covers an alert, ending last; `undefined` if none. */
export function matchingSilence(
  alert: Alert,
  silences: readonly AlertSilence[],
  now: Date,
): AlertSilence | undefined {
  let best: AlertSilence | undefined;
  let bestEnd = 0;
  for (const s of silences) {
    // ListSilences only returns silences that have started; the start is
    // not compared, so a small clock skew to the panel does not hide one.
    const end = toDate(s.endsAt)?.getTime() ?? 0;
    if (end <= now.getTime()) {
      continue;
    }
    if (s.ruleId && s.ruleId !== alert.ruleId) {
      continue;
    }
    if (s.serverId && s.serverId !== alert.serverId) {
      continue;
    }
    if (!s.ruleId && !s.serverId) {
      continue;
    }
    if (end > bestEnd) {
      best = s;
      bestEnd = end;
    }
  }
  return best;
}

const PERCENT_METRICS: ReadonlySet<AlertMetric> = new Set([
  AlertMetric.CPU,
  AlertMetric.MEM_USED_PERCENT,
  AlertMetric.DISK_USED_PERCENT,
  AlertMetric.SWAP_USED_PERCENT,
]);

/** Formats a metric value in the unit of the metric. */
export function formatMetricValue(value: number, metric: AlertMetric, locale: string): string {
  if (PERCENT_METRICS.has(metric)) {
    return formatPercent(value, locale);
  }
  if (metric === AlertMetric.LOAD1_PER_CPU) {
    return formatLoad(value, locale);
  }
  if (metric === AlertMetric.NET_RX || metric === AlertMetric.NET_TX) {
    return formatRate(value, locale);
  }
  return new Intl.NumberFormat(locale, { maximumFractionDigits: 2 }).format(value);
}

/** The value of an alert, formatted after the metric of its rule; "–" without metric. */
export function alertValueText(alert: Alert, rule: AlertRule | undefined, locale: string): string {
  const cond = rule?.condition?.kind;
  if (cond?.case !== 'metric') {
    return TEXTE.alarme.liste.unbekannt;
  }
  return formatMetricValue(alert.value, cond.value.metric, locale);
}

/** Instance details of an alert as "mountpoint /var · unit nginx.service". */
export function detailsText(alert: Alert): string {
  return Object.keys(alert.details)
    .sort()
    .map((key) => `${key} ${alert.details[key]}`)
    .join(' · ');
}

/** One row of the alert tables, everything formatted for the template. */
export interface AlertRow {
  readonly id: string;
  readonly alert: Alert;
  readonly severity: SeverityView;
  readonly serverId: string;
  readonly serverName: string;
  readonly ruleName: string;
  readonly details: string;
  readonly value: string;
  /** Relative time since firing (open) or since resolution (resolved). */
  readonly since: string;
  /** Absolute time for the tooltip. */
  readonly sinceTitle: string;
  /** "Bestätigt von … am …" or empty. */
  readonly acknowledged: string;
  readonly acknowledgeComment: string;
  /** The silence that covers the alert, if any. */
  readonly silence: AlertSilence | undefined;
  /** "Stumm bis …" or empty. */
  readonly silencedUntil: string;
  /** Notifications are suppressed (silence or maintenance window). */
  readonly suppressed: boolean;
  /** Suppressed without a matching silence: most likely the maintenance window. */
  readonly maintenance: boolean;
}

/** Context needed to build {@link AlertRow}s. */
export interface RowContext {
  readonly rules: ReadonlyMap<string, AlertRule>;
  readonly silences: readonly AlertSilence[];
  readonly now: Date;
  readonly locale: string;
}

/** Builds the table rows of a list. `resolved` switches the time column to the resolution time. */
export function toAlertRows(
  alerts: readonly Alert[],
  ctx: RowContext,
  resolved: boolean,
): AlertRow[] {
  const unknown = TEXTE.alarme.liste.unbekannt;
  return alerts.map((alert) => {
    const time = resolved ? toDate(alert.resolvedAt) : firingSince(alert);
    const ackAt = toDate(alert.acknowledgedAt);
    const silence = resolved ? undefined : matchingSilence(alert, ctx.silences, ctx.now);
    const silenceEnd = toDate(silence?.endsAt);
    return {
      id: alert.id,
      alert,
      severity: severityView(alert.severity),
      serverId: alert.serverId,
      serverName: alert.serverName || alert.serverId || unknown,
      ruleName: alert.ruleName || ctx.rules.get(alert.ruleId)?.name || unknown,
      details: detailsText(alert),
      value: alertValueText(alert, ctx.rules.get(alert.ruleId), ctx.locale),
      since: time ? formatRelative(time, ctx.now, ctx.locale) : unknown,
      sinceTitle: time ? formatDateTime(time, ctx.locale) : '',
      acknowledged:
        alert.acknowledgedBy && ackAt
          ? TEXTE.alarme.liste.bestaetigtVon(
              alert.acknowledgedBy,
              formatDateTime(ackAt, ctx.locale),
            )
          : alert.acknowledgedBy
            ? TEXTE.alarme.liste.bestaetigt
            : '',
      acknowledgeComment: alert.acknowledgeComment,
      silence,
      silencedUntil: silenceEnd
        ? TEXTE.alarme.liste.stummBis(formatDateTime(silenceEnd, ctx.locale))
        : '',
      suppressed: alert.suppressed,
      maintenance: !resolved && alert.suppressed && !silence,
    };
  });
}

/** Index of rules by id. */
export function rulesById(rules: readonly AlertRule[]): Map<string, AlertRule> {
  return new Map(rules.map((r) => [r.id, r]));
}
