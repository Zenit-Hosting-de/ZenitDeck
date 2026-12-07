import type { ZBadgeStatus } from 'zenit-ui';
import {
  ProvRunStatus,
  type ProvPlan,
  type ProvPreflightCheck,
  type ProvPreflightReport,
  type ProvRun,
  type ProvSnapshot,
  type ProvStep,
} from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { formatBytes, formatDateTime, toDate } from '../../core/format';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sProvisioning;

/** Badge colour and word; the word always accompanies the colour. */
export interface BadgeView {
  readonly badge: ZBadgeStatus;
  readonly text: string;
}

/** Badge of a run status. */
export function runStatusView(status: ProvRunStatus): BadgeView {
  const S = T.lauf.status;
  switch (status) {
    case ProvRunStatus.PLANNED:
      return { badge: 'neutral', text: S.geplant };
    case ProvRunStatus.QUEUED:
      return { badge: 'neutral', text: S.wartet };
    case ProvRunStatus.RUNNING:
      return { badge: 'info', text: S.laeuft };
    case ProvRunStatus.SUCCEEDED:
      return { badge: 'success', text: S.erfolgreich };
    case ProvRunStatus.FAILED:
      return { badge: 'danger', text: S.fehlgeschlagen };
    case ProvRunStatus.CANCELED:
      return { badge: 'warning', text: S.abgebrochen };
    case ProvRunStatus.EXPIRED:
      return { badge: 'neutral', text: S.abgelaufen };
    default:
      return { badge: 'neutral', text: S.unbekannt };
  }
}

/** True for run states that never change again. */
export function isFinalRun(status: ProvRunStatus): boolean {
  return (
    status === ProvRunStatus.SUCCEEDED ||
    status === ProvRunStatus.FAILED ||
    status === ProvRunStatus.CANCELED ||
    status === ProvRunStatus.EXPIRED
  );
}

/** Badge of a step status (`pending`, `running`, ...); '' for a plan that has not started. */
export function stepStatusView(status: string): BadgeView {
  const S = T.lauf.schritt;
  switch (status) {
    case 'running':
      return { badge: 'info', text: S.laeuft };
    case 'succeeded':
      return { badge: 'success', text: S.erfolgreich };
    case 'failed':
      return { badge: 'danger', text: S.fehlgeschlagen };
    case 'skipped':
      return { badge: 'warning', text: S.uebersprungen };
    case 'pending':
    case '':
      return { badge: 'neutral', text: S.ausstehend };
    default:
      return { badge: 'neutral', text: status };
  }
}

/** German name of an operation (`create`, `upgrade`, ...). */
export function operationText(operation: string): string {
  return T.operationen[operation] ?? operation;
}

/** German name of a step kind, with the agent operation for agent steps. */
export function stepKindText(step: Pick<ProvStep, 'kind' | 'op'>): string {
  const kind = T.schrittArten[step.kind] ?? step.kind;
  return step.kind === 'agent' && step.op ? `${kind}: ${T.agentOps[step.op] ?? step.op}` : kind;
}

/** A step prepared for display. */
export interface StepRow {
  readonly index: number;
  readonly name: string;
  readonly kindText: string;
  /** Server name, node name or '' for panel steps. */
  readonly target: string;
  readonly status: BadgeView;
  /** Error or message of the step. */
  readonly message: string;
  readonly failed: boolean;
  readonly tolerable: boolean;
}

/** A batch of steps that run in parallel. */
export interface BatchView {
  readonly batch: number;
  readonly title: string;
  /** True while this batch runs (run view only). */
  readonly current: boolean;
  readonly steps: readonly StepRow[];
  /** Pause after the batch in seconds (0 = none). */
  readonly pauseAfterSeconds: number;
}

/**
 * Groups steps by batch in ascending order; the order of the steps inside a
 * batch is kept. `serverNames` maps server ids to names; `currentBatch`
 * marks the running batch (0 = none).
 */
export function groupByBatch(
  steps: readonly ProvStep[],
  serverNames: ReadonlyMap<string, string>,
  currentBatch = 0,
): BatchView[] {
  const byBatch = new Map<number, ProvStep[]>();
  for (const s of steps) {
    const list = byBatch.get(s.batch) ?? [];
    list.push(s);
    byBatch.set(s.batch, list);
  }
  return [...byBatch.entries()]
    .sort(([a], [b]) => a - b)
    .map(([batch, list]) => ({
      batch,
      title: T.plan.batch(batch),
      current: currentBatch > 0 && batch === currentBatch,
      pauseAfterSeconds: Math.max(0, ...list.map((s) => s.pauseAfterSeconds)),
      steps: list.map((s) => ({
        index: s.index,
        name: s.name,
        kindText: stepKindText(s),
        target: (s.serverId && serverNames.get(s.serverId)) || s.nodeName || s.serverId,
        status: stepStatusView(s.status),
        message: s.error || s.message,
        failed: s.status === 'failed',
        tolerable: s.tolerable,
      })),
    }));
}

/** Facts of a plan for the preview. */
export interface PlanFacts {
  readonly operation: string;
  readonly batches: number;
  readonly steps: number;
  readonly expires: string;
}

/** Operation, counts and expiry of a plan. */
export function planFacts(plan: ProvPlan, locale: string): PlanFacts {
  const expires = toDate(plan.expiresAt);
  const batches = plan.batches || new Set(plan.steps.map((s) => s.batch)).size;
  return {
    operation: operationText(plan.operation),
    batches,
    steps: plan.steps.length,
    expires: expires ? formatDateTime(expires, locale) : '',
  };
}

/** Result of one preflight check. */
export type CheckOutcome = 'ok' | 'blocking' | 'warning';

/** A check prepared for display. */
export interface CheckRow {
  readonly name: string;
  readonly nameText: string;
  readonly outcome: CheckOutcome;
  readonly message: string;
}

/** The checks of one server (or of the whole cluster when `serverId` is ''). */
export interface ServerChecks {
  readonly serverId: string;
  readonly title: string;
  readonly blocking: number;
  readonly warnings: number;
  readonly checks: readonly CheckRow[];
}

/** Outcome of a check: a failed blocking check blocks, a failed other check warns. */
export function checkOutcome(c: Pick<ProvPreflightCheck, 'ok' | 'blocking'>): CheckOutcome {
  if (c.ok) {
    return 'ok';
  }
  return c.blocking ? 'blocking' : 'warning';
}

/** The preflight report grouped by server, cluster-wide checks first, servers in report order. */
export interface PreflightView {
  readonly ok: boolean;
  readonly blocking: number;
  readonly warnings: number;
  readonly groups: readonly ServerChecks[];
}

/** Groups a preflight report per server. */
export function preflightView(
  report: ProvPreflightReport,
  serverNames: ReadonlyMap<string, string>,
): PreflightView {
  const groups = new Map<string, CheckRow[]>();
  groups.set('', []);
  for (const c of report.checks) {
    const list = groups.get(c.serverId) ?? [];
    list.push({
      name: c.name,
      nameText: T.preflight.checks[c.name] ?? c.name,
      outcome: checkOutcome(c),
      message: c.message,
    });
    groups.set(c.serverId, list);
  }
  const out: ServerChecks[] = [];
  for (const [serverId, checks] of groups) {
    if (checks.length === 0) {
      continue;
    }
    out.push({
      serverId,
      title: serverId ? (serverNames.get(serverId) ?? serverId) : T.preflight.clusterweit,
      blocking: checks.filter((c) => c.outcome === 'blocking').length,
      warnings: checks.filter((c) => c.outcome === 'warning').length,
      checks,
    });
  }
  const blocking = out.reduce((n, g) => n + g.blocking, 0);
  return {
    ok: report.ok && blocking === 0,
    blocking,
    warnings: out.reduce((n, g) => n + g.warnings, 0),
    groups: out,
  };
}

/**
 * Parses "v1.31.4+k3s1" into comparable numbers (major, minor, patch,
 * distribution revision); `undefined` for anything else.
 */
export function parseVersion(v: string): number[] | undefined {
  const m = /^v(\d+)\.(\d+)\.(\d+)\+(?:k3s|rke2r)(\d+)$/.exec(v.trim());
  return m ? m.slice(1).map(Number) : undefined;
}

/** Negative if a < b, positive if a > b; unparsable versions sort last and compare as text. */
export function compareVersions(a: string, b: string): number {
  const pa = parseVersion(a);
  const pb = parseVersion(b);
  if (!pa || !pb) {
    return pa ? -1 : pb ? 1 : a.localeCompare(b);
  }
  for (let i = 0; i < pa.length; i++) {
    if (pa[i] !== pb[i]) {
      return pa[i] - pb[i];
    }
  }
  return 0;
}

/**
 * Versions an upgrade may go to: newer than `current`, at most one minor
 * version ahead (Kubernetes skew policy), newest first.
 */
export function upgradeTargets(versions: readonly string[], current: string): string[] {
  const cur = parseVersion(current);
  return versions
    .filter((v) => {
      const p = parseVersion(v);
      if (!p || !cur) {
        return false;
      }
      return compareVersions(v, current) > 0 && p[0] === cur[0] && p[1] - cur[1] <= 1;
    })
    .sort((a, b) => compareVersions(b, a));
}

/** A row of the snapshot table. */
export interface SnapshotRow {
  readonly id: string;
  readonly name: string;
  readonly kindText: string;
  readonly storageText: string;
  readonly location: string;
  readonly sizeText: string;
  readonly createdText: string;
  readonly createdIso: string;
  readonly createdBy: string;
}

/** Turns snapshots into table rows, newest first. */
export function toSnapshotRows(snapshots: readonly ProvSnapshot[], locale: string): SnapshotRow[] {
  return [...snapshots]
    .sort((a, b) => (toDate(b.createdAt)?.getTime() ?? 0) - (toDate(a.createdAt)?.getTime() ?? 0))
    .map((s) => {
      const created = toDate(s.createdAt);
      return {
        id: s.id,
        name: s.name,
        kindText: T.snapshots.arten[s.kind] ?? s.kind,
        storageText: T.snapshots.speicher[s.storage] ?? s.storage,
        location: s.location,
        sizeText: s.sizeBytes > 0n ? formatBytes(s.sizeBytes, locale) : '–',
        createdText: created ? formatDateTime(created, locale) : '–',
        createdIso: created?.toISOString() ?? '',
        createdBy: s.createdBy || '–',
      };
    });
}

/** Rows of runs for the history list. */
export interface RunRow {
  readonly id: string;
  readonly operation: string;
  readonly status: BadgeView;
  readonly createdText: string;
  readonly createdBy: string;
  readonly error: string;
}

export function toRunRows(runs: readonly ProvRun[], locale: string): RunRow[] {
  return runs.map((r) => {
    const created = toDate(r.createdAt);
    return {
      id: r.plan?.runId ?? '',
      operation: operationText(r.plan?.operation ?? ''),
      status: runStatusView(r.status),
      createdText: created ? formatDateTime(created, locale) : '–',
      createdBy: r.createdBy || '–',
      error: r.error,
    };
  });
}
