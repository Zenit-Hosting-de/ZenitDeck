import type { ZBadgeStatus } from 'zenit-ui';
import {
  HelmChangeAction,
  HelmReleaseStatus,
  type HelmPlan,
  type HelmRelease,
  type HelmRepository,
  type HelmResourceChange,
} from '../../../gen/zenitdeck/api/v1/helm_pb';
import { formatDateTime, toDate } from '../../core/format';
import { TEXTE } from '../../i18n/texte';

/** Text and badge colour of a status. */
export interface StatusView {
  readonly text: string;
  readonly badge: ZBadgeStatus;
}

/** German status of a release revision with its badge colour. */
export function releaseStatusView(status: HelmReleaseStatus): StatusView {
  const S = TEXTE.helm.status;
  switch (status) {
    case HelmReleaseStatus.DEPLOYED:
      return { text: S.deployed, badge: 'success' };
    case HelmReleaseStatus.FAILED:
      return { text: S.failed, badge: 'danger' };
    case HelmReleaseStatus.UNINSTALLED:
      return { text: S.uninstalled, badge: 'neutral' };
    case HelmReleaseStatus.SUPERSEDED:
      return { text: S.superseded, badge: 'neutral' };
    case HelmReleaseStatus.UNINSTALLING:
      return { text: S.uninstalling, badge: 'warning' };
    case HelmReleaseStatus.PENDING_INSTALL:
      return { text: S.pendingInstall, badge: 'info' };
    case HelmReleaseStatus.PENDING_UPGRADE:
      return { text: S.pendingUpgrade, badge: 'info' };
    case HelmReleaseStatus.PENDING_ROLLBACK:
      return { text: S.pendingRollback, badge: 'info' };
    default:
      return { text: S.unbekannt, badge: 'neutral' };
  }
}

/** True while Helm works on the release (no new action should start). */
export function isPending(status: HelmReleaseStatus): boolean {
  return (
    status === HelmReleaseStatus.PENDING_INSTALL ||
    status === HelmReleaseStatus.PENDING_UPGRADE ||
    status === HelmReleaseStatus.PENDING_ROLLBACK ||
    status === HelmReleaseStatus.UNINSTALLING
  );
}

/** German action of a planned resource change with its badge colour. */
export function changeActionView(action: HelmChangeAction): StatusView {
  const A = TEXTE.helm.plan.aktionen;
  switch (action) {
    case HelmChangeAction.CREATE:
      return { text: A.neu, badge: 'success' };
    case HelmChangeAction.UPDATE:
      return { text: A.geaendert, badge: 'warning' };
    case HelmChangeAction.DELETE:
      return { text: A.entfernt, badge: 'danger' };
    default:
      return { text: A.unbekannt, badge: 'neutral' };
  }
}

/** A release as the table shows it. */
export interface ReleaseRow {
  readonly key: string;
  readonly name: string;
  readonly namespace: string;
  readonly revision: number;
  readonly status: StatusView;
  readonly pending: boolean;
  /** "chart-1.2.3". */
  readonly chart: string;
  readonly appVersion: string;
  readonly updated: string;
}

/** Maps releases to rows: failed and pending first, then namespace and name. */
export function toReleaseRows(releases: readonly HelmRelease[], locale: string): ReleaseRow[] {
  const rank = (s: HelmReleaseStatus) =>
    s === HelmReleaseStatus.FAILED ? 0 : isPending(s) ? 1 : 2;
  return [...releases]
    .sort(
      (a, b) =>
        rank(a.status) - rank(b.status) ||
        a.namespace.localeCompare(b.namespace) ||
        a.name.localeCompare(b.name),
    )
    .map((r) => {
      const updated = toDate(r.lastDeployedAt) ?? toDate(r.firstDeployedAt);
      return {
        key: `${r.namespace}/${r.name}`,
        name: r.name,
        namespace: r.namespace,
        revision: r.revision,
        status: releaseStatusView(r.status),
        pending: isPending(r.status),
        chart: r.chartVersion ? `${r.chart}-${r.chartVersion}` : r.chart,
        appVersion: r.appVersion,
        updated: updated ? formatDateTime(updated, locale) : TEXTE.helm.unbekannt,
      };
    });
}

/** Filters release rows by name, namespace or chart (case-insensitive). */
export function filterReleaseRows(rows: readonly ReleaseRow[], query: string): ReleaseRow[] {
  const q = query.trim().toLowerCase();
  return q
    ? rows.filter(
        (r) =>
          r.name.toLowerCase().includes(q) ||
          r.namespace.toLowerCase().includes(q) ||
          r.chart.toLowerCase().includes(q),
      )
    : [...rows];
}

/** Index state of a repository for the table. */
export function repositoryIndexView(repo: HelmRepository, locale: string): StatusView {
  const R = TEXTE.helm.repositories;
  if (repo.oci) {
    return { text: R.oci, badge: 'neutral' };
  }
  if (repo.indexError) {
    return { text: R.indexFehler, badge: 'danger' };
  }
  const fetched = toDate(repo.indexFetchedAt);
  return fetched
    ? { text: R.indexStand(formatDateTime(fetched, locale)), badge: 'success' }
    : { text: R.indexAusstehend, badge: 'info' };
}

/**
 * Checks a repository URL against the pattern and the panel switches; returns
 * a German error sentence or '' when the URL is acceptable. `oci` tells
 * whether the user chose an OCI registry.
 */
export function repositoryUrlProblem(
  url: string,
  oci: boolean,
  pattern: RegExp,
  allowed: { ociEnabled: boolean; httpAllowed: boolean },
): string {
  const F = TEXTE.helm.repositoryDialog;
  const v = url.trim();
  if (!pattern.test(v)) {
    return F.urlUngueltig;
  }
  const scheme = v.slice(0, v.indexOf(':')).toLowerCase();
  if (oci) {
    if (!allowed.ociEnabled) {
      return F.ociAus;
    }
    return scheme === 'oci' ? '' : F.ociSchema;
  }
  if (scheme === 'oci') {
    return F.ociWaehlen;
  }
  if (scheme === 'http' && !allowed.httpAllowed) {
    return F.httpAus;
  }
  return '';
}

/** Counts of a plan by action. */
export function planCounts(plan: HelmPlan): { create: number; update: number; remove: number } {
  const count = (a: HelmChangeAction) => plan.changes.filter((c) => c.action === a).length;
  return {
    create: count(HelmChangeAction.CREATE),
    update: count(HelmChangeAction.UPDATE),
    remove: count(HelmChangeAction.DELETE),
  };
}

/** Title of a resource change ("Deployment web/nginx"). */
export function changeTitle(change: HelmResourceChange): string {
  const where = change.namespace ? `${change.namespace}/${change.name}` : change.name;
  return `${change.kind} ${where}`;
}

/** Byte length of a string in UTF-8. */
export function byteLength(text: string): number {
  return new TextEncoder().encode(text).length;
}

/** Parses an optional timeout field: '' gives 0, else an integer 0..max or NaN. */
export function parseTimeout(text: string, max: number): number {
  const v = text.trim();
  if (v === '') {
    return 0;
  }
  if (!/^\d+$/.test(v)) {
    return Number.NaN;
  }
  const n = Number(v);
  return n <= max ? n : Number.NaN;
}

/**
 * Input transform for optional query parameters: `withComponentInputBinding`
 * sets an input to undefined when its parameter is missing.
 */
export function optionalParam(value: string | null | undefined): string {
  return value ?? '';
}
