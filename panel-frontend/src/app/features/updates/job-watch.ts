import { computed, signal } from '@angular/core';
import {
  JobEventKind,
  JobState,
  type Job,
  type JobEvent,
} from '../../../gen/zenitdeck/api/v1/updates_pb';
import type { LogViewerEntry } from '../../placeholders/log-viewer/log-viewer';
import { eventToLogEntry, isFinalState } from './job-view';
import { updatesError, type UpdatesErrorKind, type UpdatesErrorView } from './updates-errors';
import type { JobSettings } from './updates-settings';

/**
 * State of the watch:
 * - `idle`: nothing watched
 * - `connecting`: the job or the stream is requested, no answer yet
 * - `live`: the WatchJob stream is open
 * - `reconnecting`: the stream broke, the next attempt waits for its backoff
 * - `polling`: the panel cannot stream; GetJob is polled instead
 * - `done`: the job reached a final state and all events were received
 * - `failed`: stopped by an error a retry cannot fix (see `error`)
 */
export type WatchMode =
  'idle' | 'connecting' | 'live' | 'reconnecting' | 'polling' | 'done' | 'failed';

/** What the watch needs from the outside; injected so tests can fake time and API. */
export interface JobWatchDeps {
  getJob(jobId: string, signal: AbortSignal): Promise<Job>;
  watch(
    jobId: string,
    afterSeq: bigint,
    options: { signal: AbortSignal; onOpen: () => void },
  ): AsyncIterable<JobEvent>;
  /** Waits `ms` milliseconds; resolves early when `signal` aborts. */
  sleep(ms: number, signal: AbortSignal): Promise<void>;
  /** Called once when the panel answers `Unauthenticated`; the watch stops afterwards. */
  onUnauthenticated(): void;
}

/** The part of {@link JobSettings} the watch uses. */
export type JobWatchConfig = Pick<
  JobSettings,
  'maxLines' | 'watchBackoffInitialMs' | 'watchBackoffMaxMs' | 'activeJobPollMs'
>;

/** Reconnect delay after the given number of consecutive failures (1 = first failure). */
export function watchBackoff(failures: number, config: JobWatchConfig): number {
  const exponent = Math.max(0, failures - 1);
  return Math.min(config.watchBackoffInitialMs * 2 ** exponent, config.watchBackoffMaxMs);
}

/** Error kinds a reconnect cannot fix. */
const PERMANENT: ReadonlySet<UpdatesErrorKind> = new Set<UpdatesErrorKind>([
  'forbidden',
  'invalid',
  'notFound',
  'precondition',
]);

/**
 * Live progress of one job for the job view: loads the job, then follows the
 * `WatchJob` server stream. The stream first replays the stored events after
 * the last sequence number it got, so a reconnect (exponential backoff) leaves
 * no gap and duplicates are dropped by `seq`. It ends once the job reached a
 * final state; the job is then loaded once more for its final fields.
 *
 * When the panel does not implement streaming, GetJob is polled instead (the
 * log then shows only the last message per poll). At most `maxLines` lines are
 * kept; the oldest fall out.
 */
export class JobWatch {
  private readonly jobState = signal<Job | undefined>(undefined);
  private readonly stateState = signal<JobState>(JobState.UNSPECIFIED);
  private readonly percentState = signal(-1);
  private readonly messageState = signal('');
  private readonly linesState = signal<readonly LogViewerEntry[]>([]);
  private readonly modeState = signal<WatchMode>('idle');
  private readonly errorState = signal<UpdatesErrorView | undefined>(undefined);
  private readonly retryInMsState = signal(0);
  private readonly resultState = signal('');

  /** The job as last loaded. */
  readonly job = this.jobState.asReadonly();
  /** Current state, from the stream or the last load. */
  readonly state = this.stateState.asReadonly();
  /** Last reported progress, 0..100, -1 unknown. */
  readonly percent = this.percentState.asReadonly();
  /** Last progress message. */
  readonly message = this.messageState.asReadonly();
  /** Log lines, oldest first. */
  readonly lines = this.linesState.asReadonly();
  readonly mode = this.modeState.asReadonly();
  /** Last error of loading or streaming. */
  readonly error = this.errorState.asReadonly();
  /** Delay of the pending reconnect in milliseconds, 0 if none. */
  readonly retryInMs = this.retryInMsState.asReadonly();
  /** Result JSON of the final state event. */
  readonly result = this.resultState.asReadonly();
  /** True once the job reached a final state. */
  readonly finished = computed(() => isFinalState(this.stateState()));

  private controller: AbortController | undefined;
  private lastSeq = 0n;
  private jobId = '';

  constructor(
    private readonly deps: JobWatchDeps,
    private readonly config: JobWatchConfig,
  ) {}

  /** Starts watching `jobId`; a running watch of another job stops first. */
  start(jobId: string): void {
    this.stop();
    this.jobId = jobId;
    this.lastSeq = 0n;
    this.jobState.set(undefined);
    this.stateState.set(JobState.UNSPECIFIED);
    this.percentState.set(-1);
    this.messageState.set('');
    this.linesState.set([]);
    this.errorState.set(undefined);
    this.resultState.set('');
    const controller = new AbortController();
    this.controller = controller;
    void this.run(controller.signal);
  }

  /** Stops loading and streaming; the state stays as it is. */
  stop(): void {
    this.controller?.abort();
    this.controller = undefined;
    this.retryInMsState.set(0);
    if (!['done', 'failed'].includes(this.modeState())) {
      this.modeState.set('idle');
    }
  }

  /** Takes over a job loaded or changed elsewhere (e.g. the answer of CancelJob). */
  applyJob(job: Job): void {
    if (job.id !== this.jobId) {
      return;
    }
    this.jobState.set(job);
    if (!isFinalState(this.stateState()) || isFinalState(job.state)) {
      this.stateState.set(job.state);
    }
    if (job.percent >= 0) {
      this.percentState.set(job.percent);
    }
    if (job.lastMessage) {
      this.messageState.set(job.lastMessage);
    }
  }

  private async run(signal: AbortSignal): Promise<void> {
    this.modeState.set('connecting');
    if (!(await this.load(signal))) {
      return;
    }
    let failures = 0;
    while (!signal.aborted) {
      this.modeState.set(failures === 0 ? 'connecting' : 'reconnecting');
      this.retryInMsState.set(0);
      let healthy = false;
      const markOpen = () => {
        if (!signal.aborted && !healthy) {
          healthy = true;
          this.modeState.set('live');
          this.errorState.set(undefined);
        }
      };
      try {
        for await (const event of this.deps.watch(this.jobId, this.lastSeq, {
          signal,
          onOpen: markOpen,
        })) {
          if (signal.aborted) {
            return;
          }
          markOpen();
          this.receive(event);
        }
        if (signal.aborted) {
          return;
        }
        if (isFinalState(this.stateState())) {
          await this.load(signal);
          this.finish();
          return;
        }
      } catch (err) {
        if (signal.aborted) {
          return;
        }
        const view = updatesError(err);
        if (view.kind === 'unauthenticated') {
          this.expire();
          return;
        }
        if (view.kind === 'unsupported') {
          await this.poll(signal);
          return;
        }
        this.errorState.set(view);
        if (PERMANENT.has(view.kind)) {
          this.modeState.set('failed');
          return;
        }
      }
      failures = healthy ? 1 : failures + 1;
      const delay = watchBackoff(failures, this.config);
      this.modeState.set('reconnecting');
      this.retryInMsState.set(delay);
      await this.deps.sleep(delay, signal);
    }
  }

  /** Polls GetJob until the job is final (fallback without streaming). */
  private async poll(signal: AbortSignal): Promise<void> {
    const interval = Math.max(this.config.watchBackoffInitialMs, this.config.activeJobPollMs);
    this.modeState.set('polling');
    while (!signal.aborted) {
      if (!(await this.load(signal))) {
        return;
      }
      const job = this.jobState();
      if (job?.lastMessage) {
        this.appendLine({
          id: `poll-${job.lastMessage}`,
          time: new Date(),
          priority: 6,
          unit: '',
          message: job.lastMessage,
        });
      }
      if (isFinalState(this.stateState())) {
        this.finish();
        return;
      }
      this.modeState.set('polling');
      await this.deps.sleep(interval, signal);
    }
  }

  /** Loads the job; false if the watch has to stop. */
  private async load(signal: AbortSignal): Promise<boolean> {
    try {
      const job = await this.deps.getJob(this.jobId, signal);
      if (signal.aborted) {
        return false;
      }
      this.applyJob(job);
      return true;
    } catch (err) {
      if (signal.aborted) {
        return false;
      }
      const view = updatesError(err);
      if (view.kind === 'unauthenticated') {
        this.expire();
        return false;
      }
      this.errorState.set(view);
      if (PERMANENT.has(view.kind)) {
        this.modeState.set('failed');
        return false;
      }
      // A transient failure of the first load: streaming may still work.
      return true;
    }
  }

  private receive(event: JobEvent): void {
    if (event.seq !== 0n && event.seq <= this.lastSeq) {
      return;
    }
    if (event.seq > this.lastSeq) {
      this.lastSeq = event.seq;
    }
    if (event.state !== JobState.UNSPECIFIED) {
      this.stateState.set(event.state);
    }
    if (event.kind === JobEventKind.PROGRESS) {
      if (event.percent >= 0) {
        this.percentState.set(event.percent);
      }
      if (event.message) {
        this.messageState.set(event.message);
      }
    }
    if (event.resultJson) {
      this.resultState.set(event.resultJson);
    }
    this.appendLine(eventToLogEntry(event));
  }

  private appendLine(line: LogViewerEntry): void {
    this.linesState.update((lines) => {
      if (line.id && lines.length > 0 && lines[lines.length - 1].id === line.id) {
        return lines;
      }
      const next = [...lines, line];
      const max = Math.max(1, this.config.maxLines);
      return next.length > max ? next.slice(next.length - max) : next;
    });
  }

  private finish(): void {
    this.controller = undefined;
    this.retryInMsState.set(0);
    this.errorState.set(undefined);
    this.modeState.set('done');
  }

  private expire(): void {
    this.controller?.abort();
    this.controller = undefined;
    this.modeState.set('failed');
    this.deps.onUnauthenticated();
  }
}
