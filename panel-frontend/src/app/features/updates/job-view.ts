import type { ZBadgeStatus } from 'zenit-ui';
import {
  JobEventKind,
  JobState,
  type Job,
  type JobEvent,
} from '../../../gen/zenitdeck/api/v1/updates_pb';
import { formatDateTime, toDate } from '../../core/format';
import type { LogViewerEntry } from '../../placeholders/log-viewer/log-viewer';
import { TEXTE } from '../../i18n/texte';

/** Job kinds of the updates feature. */
export const JOB_KIND = {
  refresh: 'updates.refresh',
  install: 'updates.install',
  reboot: 'updates.reboot',
  agent: 'updates.agent',
} as const;

/** Display of a job state. */
export interface JobStateView {
  readonly text: string;
  readonly badge: ZBadgeStatus;
  /** True for succeeded, failed and canceled. */
  readonly final: boolean;
}

/** True for the states a job never leaves. */
export function isFinalState(state: JobState): boolean {
  return state === JobState.SUCCEEDED || state === JobState.FAILED || state === JobState.CANCELED;
}

/** True while a job can still be canceled (queued or running). */
export function isCancelable(state: JobState): boolean {
  return state === JobState.QUEUED || state === JobState.RUNNING;
}

/**
 * Text and colour of a job state. A queued job whose start time lies in the
 * future reads "Geplant".
 */
export function jobStateView(state: JobState, runAt?: Date, now: Date = new Date()): JobStateView {
  const Z = TEXTE.updates.auftragZustaende;
  switch (state) {
    case JobState.QUEUED:
      return runAt && runAt.getTime() > now.getTime()
        ? { text: Z.geplant, badge: 'info', final: false }
        : { text: Z.wartend, badge: 'neutral', final: false };
    case JobState.RUNNING:
      return { text: Z.laeuft, badge: 'info', final: false };
    case JobState.SUCCEEDED:
      return { text: Z.erfolgreich, badge: 'success', final: true };
    case JobState.FAILED:
      return { text: Z.fehlgeschlagen, badge: 'danger', final: true };
    case JobState.CANCELED:
      return { text: Z.abgebrochen, badge: 'warning', final: true };
    default:
      return { text: Z.unbekannt, badge: 'neutral', final: false };
  }
}

/** German name of a job kind; unknown kinds are shown as they are. */
export function jobKindText(kind: string): string {
  return TEXTE.updates.auftragArten[kind] ?? kind;
}

/** Pseudo priorities of the job log, indexing `TEXTE.updates.ereignisArten`. */
export const EVENT_PRIORITY = { failed: 3, canceled: 4, state: 5, progress: 6, log: 7 } as const;

/** Priority of an event line: failures red, cancel yellow, state changes blue, the rest neutral. */
export function eventPriority(event: JobEvent): number {
  switch (event.kind) {
    case JobEventKind.STATE:
      return event.state === JobState.FAILED
        ? EVENT_PRIORITY.failed
        : event.state === JobState.CANCELED
          ? EVENT_PRIORITY.canceled
          : EVENT_PRIORITY.state;
    case JobEventKind.PROGRESS:
      return EVENT_PRIORITY.progress;
    default:
      return EVENT_PRIORITY.log;
  }
}

/** Converts a job event into a log viewer line keyed by its sequence number. */
export function eventToLogEntry(event: JobEvent): LogViewerEntry {
  let message = event.message;
  if (event.kind === JobEventKind.STATE && message === '') {
    message = jobStateView(event.state).text;
  }
  if (event.kind === JobEventKind.PROGRESS && event.percent >= 0) {
    message = message ? `${message} (${event.percent} %)` : `${event.percent} %`;
  }
  return {
    id: `seq-${event.seq}`,
    time: toDate(event.time),
    priority: eventPriority(event),
    unit: '',
    message,
  };
}

/** A row of the recent jobs table. */
export interface JobRow {
  readonly id: string;
  readonly kindText: string;
  readonly state: JobStateView;
  readonly createdText: string;
  readonly createdIso: string;
  /** Start time (scheduled run time or actual start), formatted; empty if unknown. */
  readonly startText: string;
  readonly createdBy: string;
  readonly message: string;
}

/** Turns jobs into rows of the recent jobs table. */
export function toJobRows(jobs: readonly Job[], now: Date, locale: string): JobRow[] {
  return jobs.map((job) => {
    const created = toDate(job.createdAt);
    const runAt = toDate(job.runAt);
    const started = toDate(job.startedAt) ?? runAt;
    return {
      id: job.id,
      kindText: jobKindText(job.kind),
      state: jobStateView(job.state, runAt, now),
      createdText: created ? formatDateTime(created, locale) : '–',
      createdIso: created?.toISOString() ?? '',
      startText: started ? formatDateTime(started, locale) : '–',
      createdBy: job.createdBy || '–',
      message: job.error || job.lastMessage,
    };
  });
}
