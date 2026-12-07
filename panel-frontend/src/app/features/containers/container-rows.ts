import type { ZBadgeStatus, ZSort } from 'zenit-ui';
import type {
  Container,
  ContainerImage,
  ContainerNetwork,
  ContainerPort,
  ContainerVolume,
} from '../../../gen/zenitdeck/api/v1/containers_pb';
import { formatBytes, formatDateTime, formatRelative, toDate } from '../../core/format';
import { TEXTE } from '../../i18n/texte';

/** Operations of the row menu. */
export type ContainerOp = 'start' | 'stop' | 'restart' | 'remove';

/** Operations that are confirmed first (remove has its own name dialog). */
export const CONFIRMED_OPS: ReadonlySet<ContainerOp> = new Set<ContainerOp>(['stop', 'restart']);

/** Badge and German text of a container state. */
export interface StateView {
  readonly text: string;
  readonly badge: ZBadgeStatus;
}

/** One row of the container table. */
export interface ContainerRow {
  readonly id: string;
  readonly shortId: string;
  readonly name: string;
  readonly image: string;
  readonly stateKey: string;
  readonly state: StateView;
  readonly status: string;
  readonly ports: string;
  readonly created: Date | undefined;
  readonly createdText: string;
  readonly createdTitle: string;
  /** "projekt/dienst" when the container belongs to a Compose project; empty otherwise. */
  readonly compose: string;
  readonly ops: readonly ContainerOp[];
}

const STATE_BADGES: Readonly<Record<string, ZBadgeStatus>> = {
  running: 'success',
  restarting: 'warning',
  paused: 'info',
  created: 'neutral',
  exited: 'neutral',
  dead: 'danger',
  removing: 'warning',
};

/** Order of the states when sorting by state (problems first). */
const STATE_ORDER: readonly string[] = [
  'dead',
  'restarting',
  'paused',
  'removing',
  'exited',
  'created',
  'running',
];

/** Badge and text of a runtime state; unknown states stay readable. */
export function stateView(state: string): StateView {
  const key = state.toLowerCase();
  const text =
    TEXTE.container.zustaende[key] ?? (state || TEXTE.container.zustaende['unbekannt']);
  return { text, badge: STATE_BADGES[key] ?? 'neutral' };
}

/** Operations offered for a state: start when stopped, stop/restart when running, remove always. */
export function opsFor(state: string): ContainerOp[] {
  switch (state.toLowerCase()) {
    case 'running':
    case 'restarting':
      return ['restart', 'stop', 'remove'];
    case 'paused':
      return ['stop', 'remove'];
    case 'removing':
      return [];
    default:
      return ['start', 'remove'];
  }
}

/** "0.0.0.0:8080→80/tcp, 443/tcp"; ports without public mapping only show the private port. */
export function formatPorts(ports: readonly ContainerPort[]): string {
  const seen = new Set<string>();
  const parts: string[] = [];
  const sorted = [...ports].sort(
    (a, b) => a.privatePort - b.privatePort || a.publicPort - b.publicPort,
  );
  for (const p of sorted) {
    const proto = p.protocol || 'tcp';
    const text = p.publicPort
      ? `${p.ip && p.ip !== '::' ? `${p.ip}:` : ''}${p.publicPort}→${p.privatePort}/${proto}`
      : `${p.privatePort}/${proto}`;
    // Docker lists a published port once for IPv4 and once for IPv6.
    const key = p.publicPort ? `${p.publicPort}→${p.privatePort}/${proto}` : text;
    if (!seen.has(key)) {
      seen.add(key);
      parts.push(text);
    }
  }
  return parts.join(', ');
}

/** First 12 characters of a hex id (without a "sha256:" prefix). */
export function shortId(id: string): string {
  return id.replace(/^sha256:/, '').slice(0, 12);
}

/** Converts containers to table rows. */
export function toContainerRows(
  list: readonly Container[],
  now: Date,
  locale: string,
): ContainerRow[] {
  return list.map((c) => {
    const created = toDate(c.createdAt);
    return {
      id: c.id,
      shortId: shortId(c.id),
      name: c.name || shortId(c.id),
      image: c.image,
      stateKey: c.state.toLowerCase(),
      state: stateView(c.state),
      status: c.status,
      ports: formatPorts(c.ports) || TEXTE.container.keinePorts,
      created,
      createdText: created ? formatRelative(created, now, locale) : '',
      createdTitle: created ? formatDateTime(created, locale) : '',
      compose: c.composeProject ? `${c.composeProject}/${c.composeService}` : '',
      ops: opsFor(c.state),
    };
  });
}

/** Rows whose name, image or compose project contains `search` (case-insensitive). */
export function filterContainerRows(rows: readonly ContainerRow[], search: string): ContainerRow[] {
  const q = search.trim().toLowerCase();
  if (!q) {
    return [...rows];
  }
  return rows.filter(
    (r) =>
      r.name.toLowerCase().includes(q) ||
      r.image.toLowerCase().includes(q) ||
      r.compose.toLowerCase().includes(q),
  );
}

/** Sorts rows by a column of the table; ties are broken by name. */
export function sortContainerRows(
  rows: readonly ContainerRow[],
  sort: ZSort | null,
): ContainerRow[] {
  const out = [...rows];
  const byName = (a: ContainerRow, b: ContainerRow) => a.name.localeCompare(b.name);
  if (!sort) {
    return out.sort(byName);
  }
  const dir = sort.direction === 'desc' ? -1 : 1;
  const cmp = (a: ContainerRow, b: ContainerRow): number => {
    switch (sort.key) {
      case 'image':
        return a.image.localeCompare(b.image);
      case 'state':
        return rank(a.stateKey) - rank(b.stateKey);
      case 'created':
        return (a.created?.getTime() ?? 0) - (b.created?.getTime() ?? 0);
      default:
        return byName(a, b);
    }
  };
  return out.sort((a, b) => dir * cmp(a, b) || byName(a, b));
}

function rank(state: string): number {
  const i = STATE_ORDER.indexOf(state);
  return i < 0 ? STATE_ORDER.length : i;
}

/** Replaces the container with the same id (after an action), keeping the order. */
export function replaceContainer(list: readonly Container[], c: Container): Container[] {
  return list.map((x) => (x.id === c.id ? c : x));
}

// ---------------------------------------------------------------- images

/** One row of the image table. */
export interface ImageRow {
  readonly id: string;
  readonly shortId: string;
  /** Tags, or the "<none>" text for dangling images. */
  readonly tags: readonly string[];
  /** Name used in dialogs: first tag or the short id. */
  readonly label: string;
  readonly size: string;
  readonly created: string;
  readonly containers: string;
  readonly unused: boolean;
}

export function toImageRows(
  list: readonly ContainerImage[],
  now: Date,
  locale: string,
): ImageRow[] {
  const T = TEXTE.container.images;
  return list
    .map((i) => {
      const tags = i.repoTags.filter((t) => t && t !== '<none>:<none>');
      const created = toDate(i.createdAt);
      return {
        id: i.id,
        shortId: shortId(i.id),
        tags: tags.length > 0 ? tags : [T.ohneTag],
        label: tags[0] ?? shortId(i.id),
        size: formatBytes(i.sizeBytes, locale),
        created: created ? formatRelative(created, now, locale) : '',
        containers: i.containers < 0 ? T.unbekannt : String(i.containers),
        unused: i.containers === 0,
      };
    })
    .sort((a, b) => a.label.localeCompare(b.label));
}

// ---------------------------------------------------------------- volumes / networks

export interface VolumeRow {
  readonly name: string;
  readonly driver: string;
  readonly mountpoint: string;
  readonly size: string;
  readonly refs: string;
  readonly created: string;
}

export function toVolumeRows(
  list: readonly ContainerVolume[],
  now: Date,
  locale: string,
): VolumeRow[] {
  return list
    .map((v) => {
      const created = toDate(v.createdAt);
      return {
        name: v.name,
        driver: v.driver,
        mountpoint: v.mountpoint,
        size: v.sizeBytes < 0n ? '–' : formatBytes(v.sizeBytes, locale),
        refs: v.refCount < 0 ? '–' : String(v.refCount),
        created: created ? formatRelative(created, now, locale) : '',
      };
    })
    .sort((a, b) => a.name.localeCompare(b.name));
}

export interface NetworkRow {
  readonly id: string;
  readonly name: string;
  readonly driver: string;
  readonly scope: string;
  readonly subnets: string;
  readonly containers: string;
  readonly internal: boolean;
}

export function toNetworkRows(list: readonly ContainerNetwork[]): NetworkRow[] {
  return list
    .map((n) => ({
      id: n.id,
      name: n.name,
      driver: n.driver,
      scope: n.scope,
      subnets: n.subnets.join(', ') || '–',
      containers: n.containers < 0 ? '–' : String(n.containers),
      internal: n.internal,
    }))
    .sort((a, b) => a.name.localeCompare(b.name));
}

// ---------------------------------------------------------------- validation

/** Splits a command line into an argument array; `undefined` if an argument is invalid. */
export function parseCommand(
  text: string,
  argPattern: RegExp,
  maxArgs: number,
): string[] | undefined {
  const args = text
    .trim()
    .split(/\s+/)
    .filter((a) => a !== '');
  if (args.length === 0 || args.length > maxArgs || !args.every((a) => argPattern.test(a))) {
    return undefined;
  }
  return args;
}

/** True if `ref` is a valid image reference (mirrors the panel check). */
export function validImageRef(ref: string, pattern: RegExp, maxLength: number): boolean {
  return ref.length > 0 && ref.length <= maxLength && pattern.test(ref);
}
