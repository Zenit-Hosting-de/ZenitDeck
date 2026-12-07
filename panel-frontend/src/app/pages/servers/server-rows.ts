import type { ZSort } from 'zenit-ui';
import type { Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import { formatDateTime, formatRelative, toDate } from '../../core/format';
import { statusView, type StatusView } from '../../core/server-status';
import { TEXTE } from '../../i18n/texte';
import { formatLabel, labelsToRows } from '../../shared/label-editor/labels';

/** Labels shown per row before the rest collapses into "+N". */
export const VISIBLE_LABELS = 3;

/** One row of the server table, already formatted for display. */
export interface ServerRow {
  readonly id: string;
  readonly name: string;
  readonly status: StatusView;
  readonly labels: readonly string[];
  readonly hiddenLabels: readonly string[];
  readonly os: string;
  readonly kernel: string;
  readonly arch: string;
  readonly agentVersion: string;
  readonly lastSeen: Date | undefined;
  readonly lastSeenText: string;
  readonly lastSeenTitle: string;
}

/** Turns API servers into table rows. `now` anchors the relative times. */
export function toServerRows(servers: readonly Server[], now: Date, locale: string): ServerRow[] {
  return servers.map((server) => {
    const labels = labelsToRows(server.labels).map((row) => formatLabel(row.key, row.value));
    const inventory = server.inventory;
    const lastSeen = toDate(server.lastSeenAt);
    const os = [inventory?.osName, inventory?.osVersion].filter(Boolean).join(' ');
    return {
      id: server.id,
      name: server.name,
      status: statusView(server.status),
      labels: labels.slice(0, VISIBLE_LABELS),
      hiddenLabels: labels.slice(VISIBLE_LABELS),
      os: os || TEXTE.server.unbekannt,
      kernel: inventory?.kernel || TEXTE.server.unbekannt,
      arch: inventory?.arch || TEXTE.server.unbekannt,
      agentVersion: server.agentVersion || TEXTE.server.unbekannt,
      lastSeen,
      lastSeenText: lastSeen ? formatRelative(lastSeen, now, locale) : TEXTE.server.nie,
      lastSeenTitle: lastSeen ? formatDateTime(lastSeen, locale) : '',
    };
  });
}

/** Order of the status column: online first. */
const STATUS_RANK: Record<StatusView['badge'], number> = {
  success: 0,
  warning: 1,
  danger: 2,
  info: 3,
  neutral: 4,
};

/** Sorts rows as the table header asked; `null` keeps the API order. */
export function sortServerRows(rows: readonly ServerRow[], sort: ZSort | null): ServerRow[] {
  const sorted = [...rows];
  if (!sort) {
    return sorted;
  }
  const dir = sort.direction === 'asc' ? 1 : -1;
  const byName = (a: ServerRow, b: ServerRow) => a.name.localeCompare(b.name, 'de');
  return sorted.sort((a, b) => {
    let result: number;
    switch (sort.key) {
      case 'status':
        result = STATUS_RANK[a.status.badge] - STATUS_RANK[b.status.badge];
        break;
      case 'lastSeen':
        result = (a.lastSeen?.getTime() ?? 0) - (b.lastSeen?.getTime() ?? 0);
        break;
      case 'os':
      case 'kernel':
      case 'arch':
      case 'agentVersion':
        result = a[sort.key].localeCompare(b[sort.key], 'de', { numeric: true });
        break;
      default:
        result = byName(a, b);
    }
    return dir * (result || byName(a, b));
  });
}
