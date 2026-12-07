import type { ZBadgeStatus } from 'zenit-ui';
import {
  RolloutStatus,
  RolloutStepStatus,
  type Rollout,
  type RolloutAction,
  type RolloutStep,
  type RolloutTarget,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { InstallMode, RebootPolicy } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { formatDateTime, formatDuration, toDate } from '../../core/format';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.rollouts;

/** Badge colour and word of a status; the word always accompanies the colour. */
export interface BadgeView {
  readonly badge: ZBadgeStatus;
  readonly text: string;
}

/** Badge of a rollout status. */
export function rolloutStatusView(status: RolloutStatus): BadgeView {
  switch (status) {
    case RolloutStatus.PENDING:
      return { badge: 'neutral', text: T.status.wartet };
    case RolloutStatus.RUNNING:
      return { badge: 'info', text: T.status.laeuft };
    case RolloutStatus.PAUSED:
      return { badge: 'warning', text: T.status.pausiert };
    case RolloutStatus.PAUSED_ON_FAILURE:
      return { badge: 'danger', text: T.status.angehalten };
    case RolloutStatus.SUCCEEDED:
      return { badge: 'success', text: T.status.erfolgreich };
    case RolloutStatus.FAILED:
      return { badge: 'danger', text: T.status.fehlgeschlagen };
    case RolloutStatus.ABORTED:
      return { badge: 'neutral', text: T.status.abgebrochen };
    default:
      return { badge: 'neutral', text: T.status.unbekannt };
  }
}

/** Badge of a rollout step status. */
export function stepStatusView(status: RolloutStepStatus): BadgeView {
  switch (status) {
    case RolloutStepStatus.PENDING:
      return { badge: 'neutral', text: T.schritt.ausstehend };
    case RolloutStepStatus.RUNNING:
      return { badge: 'info', text: T.schritt.laeuft };
    case RolloutStepStatus.SUCCEEDED:
      return { badge: 'success', text: T.schritt.erfolgreich };
    case RolloutStepStatus.FAILED:
      return { badge: 'danger', text: T.schritt.fehlgeschlagen };
    case RolloutStepStatus.SKIPPED:
      return { badge: 'warning', text: T.schritt.uebersprungen };
    case RolloutStepStatus.ABORTED:
      return { badge: 'neutral', text: T.schritt.abgebrochen };
    default:
      return { badge: 'neutral', text: T.schritt.unbekannt };
  }
}

/** Statuses after which nothing changes any more. */
const FINAL: ReadonlySet<RolloutStatus> = new Set([
  RolloutStatus.SUCCEEDED,
  RolloutStatus.FAILED,
  RolloutStatus.ABORTED,
]);

/** Statuses the list filter "Aktiv" asks the panel for. */
export const ACTIVE_STATUSES: readonly RolloutStatus[] = [
  RolloutStatus.PENDING,
  RolloutStatus.RUNNING,
  RolloutStatus.PAUSED,
  RolloutStatus.PAUSED_ON_FAILURE,
];

/** Statuses the list filter "Beendet" asks the panel for. */
export const FINAL_STATUSES: readonly RolloutStatus[] = [...FINAL];

/** True once the rollout reached a final state. */
export function isFinalRollout(status: RolloutStatus): boolean {
  return FINAL.has(status);
}

/** Which of pause, resume and abort the state allows (the panel checks again). */
export interface RolloutControls {
  readonly pause: boolean;
  readonly resume: boolean;
  readonly abort: boolean;
}

/** The actions a rollout in `status` offers. */
export function rolloutControls(status: RolloutStatus): RolloutControls {
  return {
    pause: status === RolloutStatus.PENDING || status === RolloutStatus.RUNNING,
    resume: status === RolloutStatus.PAUSED || status === RolloutStatus.PAUSED_ON_FAILURE,
    abort: !isFinalRollout(status) && status !== RolloutStatus.UNSPECIFIED,
  };
}

/** Display name: the given name or a short form of the id. */
export function rolloutName(rollout: Pick<Rollout, 'id' | 'name'>): string {
  return rollout.name.trim() || T.ohneName(rollout.id);
}

/** Human readable workflow kind ("Rollout", "Cluster angleichen"). */
export function rolloutKindText(kind: string): string {
  if (kind === 'cluster.reconcile') {
    return T.art['angleichen'];
  }
  return T.art['rollout'];
}

/** One sentence describing the action of a rollout. */
export function actionText(action: RolloutAction | undefined): string {
  const a = action?.action;
  switch (a?.case) {
    case 'installUpdates': {
      const v = a.value;
      const scope =
        v.mode === InstallMode.SECURITY
          ? T.aktion.updatesSicherheit
          : v.mode === InstallMode.NAMES
            ? T.aktion.updatesAuswahl(v.names.length)
            : T.aktion.updatesAlle;
      const reboot =
        v.rebootPolicy === RebootPolicy.ALWAYS
          ? T.aktion.mitNeustartImmer
          : v.rebootPolicy === RebootPolicy.IF_REQUIRED
            ? T.aktion.mitNeustartWennNoetig
            : '';
      return reboot ? `${scope}, ${reboot}` : scope;
    }
    case 'restartUnit':
      return T.aktion.dienstNeustart(a.value.unit);
    case 'reconcile':
      return T.aktion.angleichen(a.value.itemIds.length);
    case 'reboot':
      return T.aktion.neustart;
    case 'playbook':
      return T.aktion.playbook;
    default:
      return T.aktion.unbekannt;
  }
}

/** True if the action restarts servers (admin role and fresh second factor on the panel). */
export function rebootsServers(action: RolloutAction | undefined): boolean {
  const a = action?.action;
  if (a?.case === 'reboot') {
    return true;
  }
  return (
    a?.case === 'installUpdates' &&
    a.value.rebootPolicy !== RebootPolicy.NEVER &&
    a.value.rebootPolicy !== RebootPolicy.UNSPECIFIED
  );
}

/** One line describing the target of a rollout. */
export function targetText(target: RolloutTarget | undefined): string {
  const t = target?.target;
  switch (t?.case) {
    case 'cluster':
      return t.value.roles.length > 0
        ? T.ziel.clusterRollen(t.value.roles.join(', '))
        : T.ziel.cluster;
    case 'servers':
      return T.ziel.server(t.value.serverIds.length);
    case 'labels':
      return T.ziel.labels(
        Object.entries(t.value.match)
          .map(([k, v]) => `${k}=${v}`)
          .join(', '),
      );
    default:
      return T.ziel.unbekannt;
  }
}

/** The cluster a rollout belongs to, from its field or its target; empty if none. */
export function rolloutClusterId(rollout: Rollout): string {
  if (rollout.clusterId) {
    return rollout.clusterId;
  }
  const t = rollout.target?.target;
  return t?.case === 'cluster' ? t.value.clusterId : '';
}

/** Summary of the strategy, e.g. "2 Server pro Batch, bis 1 Fehler, Pause 30 s". */
export function strategyText(rollout: Rollout): string {
  const s = rollout.strategy;
  const batch = s && s.batchSize > 0 ? T.batchGroesse(s.batchSize) : T.batchStandard;
  return T.strategieText(batch, s?.maxFailures ?? 0, T.sekunden(s?.pauseBetweenSeconds ?? 0));
}

/** Progress figures of a rollout. */
export interface RolloutProgress {
  /** Steps that reached a final state (succeeded, failed or skipped). */
  readonly done: number;
  readonly total: number;
  readonly failed: number;
  /** 0..100 */
  readonly percent: number;
  readonly text: string;
  readonly label: string;
}

/** Progress of a rollout from its counters. */
export function rolloutProgress(rollout: Rollout): RolloutProgress {
  const total = rollout.stepsTotal;
  const done = rollout.stepsSucceeded + rollout.stepsFailed + rollout.stepsSkipped;
  return {
    done,
    total,
    failed: rollout.stepsFailed,
    percent: total > 0 ? Math.round((done / total) * 100) : 0,
    text: T.fortschritt(done, total),
    label: T.fortschrittLabel(done, total, rollout.stepsFailed),
  };
}

/** A step prepared for the batch table. */
export interface StepRow {
  readonly id: string;
  readonly serverId: string;
  readonly serverName: string;
  readonly status: BadgeView;
  readonly failed: boolean;
  /** Error first, otherwise the last message. */
  readonly message: string;
  readonly childJobId: string;
  /** `undefined` while no health check ran. */
  readonly healthy: boolean | undefined;
  readonly healthReasons: string;
  /** Start time and duration, e.g. "07.12.2026, 12:00 (3 min)"; empty while pending. */
  readonly timeText: string;
}

/** Converts a step for display. */
export function toStepRow(step: RolloutStep, now: Date, locale: string): StepRow {
  const started = toDate(step.startedAt);
  const finished = toDate(step.finishedAt);
  let timeText = '';
  if (started) {
    const end = finished ?? now;
    const seconds = Math.max(0, (end.getTime() - started.getTime()) / 1000);
    timeText = `${formatDateTime(started, locale)} (${formatDuration(seconds)})`;
  }
  return {
    id: step.id || `${step.batch}-${step.index}`,
    serverId: step.serverId,
    serverName: step.serverName || step.serverId,
    status: stepStatusView(step.status),
    failed: step.status === RolloutStepStatus.FAILED,
    message: step.error || step.message,
    childJobId: step.childJobId,
    healthy: step.health ? step.health.healthy : undefined,
    healthReasons: step.health?.reasons.join('; ') ?? '',
    timeText,
  };
}
