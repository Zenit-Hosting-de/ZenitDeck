import type { ZAlertStatus, ZSpecItem } from 'zenit-ui';
import { ServerStatus, type Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import type { AgentHealthSettings } from '../../core/settings/app-settings';
import {
  NBSP,
  formatDateTime,
  formatDuration,
  formatMilliseconds,
  formatRelative,
  toDate,
} from '../../core/format';
import { TEXTE } from '../../i18n/texte';

const Z = TEXTE.agentZustand;

/**
 * State of the agent certificate:
 * - `ok`: valid, renewal not (yet) overdue,
 * - `overdue`: the renewal due date plus the configured grace has passed,
 * - `expired`: the certificate is no longer valid, the agent is locked out,
 * - `none`: the panel knows no unrevoked certificate of the server.
 */
export type CertState = 'ok' | 'overdue' | 'expired' | 'none';

/** A `z-alert` to show on the detail page. */
export interface HealthAlert {
  readonly status: Extract<ZAlertStatus, 'warning' | 'danger'>;
  readonly icon: string;
  readonly title: string;
  readonly text: string;
}

/** Certificate facts and the alert of the detail page. */
export interface CertView {
  readonly state: CertState;
  /** Serial, issue date, expiry and renewal due date; empty without certificate. */
  readonly items: ZSpecItem[];
  readonly alert: HealthAlert | undefined;
}

/** Badge of a server row whose certificate needs attention. */
export interface CertBadge {
  readonly text: string;
  readonly title: string;
}

/** Classifies the certificate of a server at `now`. */
export function certState(server: Server, now: Date, settings: AgentHealthSettings): CertState {
  const cert = server.certificate;
  const notAfter = toDate(cert?.notAfter);
  if (!cert || !notAfter) {
    return 'none';
  }
  if (now.getTime() >= notAfter.getTime()) {
    return 'expired';
  }
  const due = toDate(cert.renewalDueAt);
  if (due && now.getTime() > due.getTime() + settings.certRenewalGraceMs) {
    return 'overdue';
  }
  return 'ok';
}

/** Certificate panel and alert of the detail page. */
export function certView(
  server: Server,
  now: Date,
  locale: string,
  settings: AgentHealthSettings,
): CertView {
  const state = certState(server, now, settings);
  const cert = server.certificate;
  if (state === 'none' || !cert) {
    return { state: 'none', items: [], alert: undefined };
  }
  const dated = (term: string, date: Date | undefined): ZSpecItem => ({
    term,
    value: date ? formatDateTime(date, locale) : TEXTE.server.unbekannt,
    note: date ? formatRelative(date, now, locale) : undefined,
  });
  const notAfter = toDate(cert.notAfter);
  const items: ZSpecItem[] = [
    { term: Z.felder.zustand, value: Z.zertifikat[state] },
    { term: Z.felder.seriennummer, value: cert.serial || TEXTE.server.unbekannt, mono: true },
    dated(Z.felder.ausgestellt, toDate(cert.issuedAt)),
    dated(Z.felder.gueltigBis, notAfter),
    dated(Z.felder.erneuerungFaellig, toDate(cert.renewalDueAt)),
  ];
  let alert: HealthAlert | undefined;
  if (state === 'expired' && notAfter) {
    alert = {
      status: 'danger',
      icon: 'error',
      title: Z.abgelaufenTitel,
      text: Z.abgelaufenText(formatDateTime(notAfter, locale)),
    };
  } else if (state === 'overdue' && notAfter) {
    alert = {
      status: 'warning',
      icon: 'warning',
      title: Z.ueberfaelligTitel,
      text: Z.ueberfaelligText(
        formatDateTime(notAfter, locale),
        formatRelative(notAfter, now, locale),
      ),
    };
  }
  return { state, items, alert };
}

/** Warning badge of a server row, or `undefined` when the certificate needs no attention. */
export function certBadge(
  server: Server,
  now: Date,
  settings: AgentHealthSettings,
): CertBadge | undefined {
  const state = certState(server, now, settings);
  if (state !== 'overdue' && state !== 'expired') {
    return undefined;
  }
  return { text: Z.badge[state], title: Z.badgeHinweis[state] };
}

/** Clock facts and the alert of the detail page. */
export interface ClockView {
  /** The offset as spec item; empty while the agent is not connected. */
  readonly items: ZSpecItem[];
  readonly alert: HealthAlert | undefined;
}

/**
 * Formats the absolute size of a clock offset: "850 ms", "45,2 s" or
 * "3 min" from one minute on.
 */
export function formatOffset(offsetMs: number, locale: string): string {
  const abs = Math.abs(offsetMs);
  if (abs < 1000) {
    return formatMilliseconds(Math.round(abs), locale);
  }
  if (abs < 60_000) {
    const seconds = new Intl.NumberFormat(locale, { maximumFractionDigits: 1 }).format(abs / 1000);
    return `${seconds}${NBSP}s`;
  }
  return formatDuration(abs / 1000);
}

/**
 * Clock offset of a connected agent and the matching alert: danger when the
 * agent refuses signed actions because its clock is too far off, a warning
 * when the offset exceeds the configured threshold. The panel only reports
 * the offset while the agent is connected, so an offline server shows nothing.
 */
export function clockView(
  server: Server,
  locale: string,
  settings: AgentHealthSettings,
): ClockView {
  if (server.status !== ServerStatus.ONLINE || server.clockOffsetMs === undefined) {
    return { items: [], alert: undefined };
  }
  const offset = Number(server.clockOffsetMs);
  const size = formatOffset(offset, locale);
  const text = offset === 0 ? Z.uhrSynchron : Z.uhrAbweichung(size, offset > 0);
  const items: ZSpecItem[] = [
    {
      term: Z.felder.uhr,
      value: text,
      note: server.actionsClockOk ? undefined : Z.aktionenGesperrt,
    },
  ];
  if (!server.actionsClockOk) {
    return {
      items,
      alert: {
        status: 'danger',
        icon: 'error',
        title: Z.uhrGesperrtTitel,
        text: Z.uhrGesperrtText(text),
      },
    };
  }
  if (Math.abs(offset) > settings.clockSkewWarnMs) {
    return {
      items,
      alert: {
        status: 'warning',
        icon: 'schedule',
        title: Z.uhrWarnungTitel,
        text: Z.uhrWarnungText(text),
      },
    };
  }
  return { items, alert: undefined };
}

/** Alerts of the detail page, danger first: what blocks the agent now outranks what will block it. */
export function healthAlerts(cert: CertView, clock: ClockView): HealthAlert[] {
  const alerts = [clock.alert, cert.alert].filter((alert) => alert !== undefined);
  return [
    ...alerts.filter((a) => a.status === 'danger'),
    ...alerts.filter((a) => a.status !== 'danger'),
  ];
}
