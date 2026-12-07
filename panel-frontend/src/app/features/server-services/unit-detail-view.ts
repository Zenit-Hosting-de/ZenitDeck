import type { ZSpecItem } from 'zenit-ui';
import type { Unit } from '../../../gen/zenitdeck/agent/v1/services_pb';
import { NBSP, formatBytes, formatDateTime, formatRelative, toDate } from '../../core/format';
import { unitStateView } from './unit-rows';
import { TEXTE } from '../../i18n/texte';

/** Formats CPU time in nanoseconds, e.g. "1,5 s" or "2 min 3 s". */
export function formatCpuTime(nsec: bigint, locale: string): string {
  const seconds = Number(nsec) / 1e9;
  if (seconds < 60) {
    const number = new Intl.NumberFormat(locale, { maximumFractionDigits: seconds < 10 ? 2 : 1 }).format(
      seconds,
    );
    return `${number}${NBSP}s`;
  }
  const total = Math.floor(seconds);
  const hours = Math.floor(total / 3600);
  const minutes = Math.floor((total % 3600) / 60);
  const rest = total % 60;
  return hours > 0
    ? `${hours}${NBSP}h ${minutes}${NBSP}min`
    : `${minutes}${NBSP}min ${rest}${NBSP}s`;
}

/** Status facts of a unit for `z-spec-list`. */
export function unitDetailItems(unit: Unit, now: Date, locale: string): ZSpecItem[] {
  const T = TEXTE.dienste.detail;
  const none = T.keinWert;
  const since = toDate(unit.since);
  return [
    { term: T.beschreibung, value: unit.description || none },
    { term: T.zustand, value: unitStateView(unit.activeState, '').text },
    { term: T.unterzustand, value: unit.subState || none, mono: true },
    { term: T.ladezustand, value: unit.loadState || none, mono: true },
    {
      term: T.autostart,
      value: unit.unitFileState
        ? (TEXTE.dienste.autostartZustaende[unit.unitFileState] ?? unit.unitFileState)
        : none,
    },
    { term: T.hauptPid, value: unit.mainPid > 0 ? String(unit.mainPid) : none, mono: true },
    {
      term: T.seit,
      value: since ? formatDateTime(since, locale) : none,
      note: since ? formatRelative(since, now, locale) : undefined,
    },
    {
      term: T.speicher,
      value: unit.memoryBytes === undefined ? none : formatBytes(unit.memoryBytes, locale),
      mono: true,
    },
    {
      term: T.cpuZeit,
      value: unit.cpuNsec === undefined ? none : formatCpuTime(unit.cpuNsec, locale),
      mono: true,
    },
    { term: T.neustarts, value: String(unit.restarts), mono: true },
  ];
}
