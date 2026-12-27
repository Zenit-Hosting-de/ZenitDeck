import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  PendingTasks,
  effect,
  inject,
  input,
  output,
  signal,
  untracked,
} from '@angular/core';
import {
  ZBadge,
  ZButton,
  ZIcon,
  ZPanel,
  ZPanelActions,
  ZTable,
  ZTableContainer,
  type ZBadgeStatus,
} from 'zenit-ui';
import {
  JobState,
  type Job,
  type UpdateAgentsResponse,
} from '../../../gen/zenitdeck/api/v1/updates_pb';
import { formatPercent, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { runLimited } from './fleet-rows';
import { JobProgress } from './job-progress';
import { isFinalState, jobStateView } from './job-view';
import { UpdatesApi } from './updates-api';
import { UPDATES_SETTINGS } from './updates-settings';
import { TEXTE } from '../../i18n/texte';

/** One row of the result table. */
export interface AgentResultRow {
  readonly serverId: string;
  readonly name: string;
  readonly from: string;
  readonly jobId: string;
  readonly state: { readonly text: string; readonly badge: ZBadgeStatus; readonly final: boolean };
  /** Skip reason, job error, last progress message and percentage. */
  readonly message: string;
}

/** Rows of the result table from the answer and the polled jobs. */
export function toAgentResultRows(
  res: UpdateAgentsResponse,
  jobs: ReadonlyMap<string, Job>,
  locale: string,
  now: Date = new Date(),
): AgentResultRow[] {
  const R = TEXTE.updates.agent.ergebnis;
  return res.targets.map((t) => {
    const base = {
      serverId: t.serverId,
      name: t.serverName || t.serverId,
      from: t.currentVersion || TEXTE.updates.agent.unbekannt,
      jobId: t.jobId,
    };
    if (!t.jobId) {
      return {
        ...base,
        state: { text: R.uebersprungen, badge: 'neutral' as const, final: true },
        message: t.skippedReason,
      };
    }
    const job = jobs.get(t.jobId);
    if (!job) {
      // Not loaded yet: UpdateAgents has just enqueued it.
      return { ...base, state: jobStateView(JobState.QUEUED, undefined, now), message: '' };
    }
    const state = jobStateView(job.state, toDate(job.runAt), now);
    const percent = !state.final && job.percent >= 0 ? formatPercent(job.percent, locale) : '';
    const message = job.error || [job.lastMessage, percent].filter((x) => x).join(' · ');
    return { ...base, state, message };
  });
}

/**
 * Result of an agent update (UpdateAgents): one row per server with the
 * previous version, the skip reason or the state of its "updates.agent" job
 * (polled until final) and a button that opens the live {@link JobProgress}
 * of that job. With a single job it opens right away.
 */
@Component({
  selector: 'app-agent-update-results',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [JobProgress, ZBadge, ZButton, ZIcon, ZPanel, ZPanelActions, ZTable, ZTableContainer],
  template: `
    <z-panel
      [title]="R.titel(result().version)"
      headingLevel="2"
      flush
      data-testid="agent-update-results"
    >
      <button
        zPanelActions
        zBtn="ghost"
        iconOnly
        size="sm"
        type="button"
        [attr.aria-label]="R.schliessen"
        (click)="closed.emit()"
      >
        <z-icon name="close" />
      </button>
      <z-table-container [ariaLabel]="R.region">
        <table zTable>
          <thead>
            <tr>
              <th>{{ R.spalten.server }}</th>
              <th>{{ R.spalten.von }}</th>
              <th>{{ R.spalten.zustand }}</th>
              <th>{{ R.spalten.aktion }}</th>
            </tr>
          </thead>
          <tbody>
            @for (row of rows(); track row.serverId) {
              <tr
                data-testid="agent-result-row"
                [attr.aria-current]="shown() === row.jobId && row.jobId ? 'true' : null"
              >
                <td>{{ row.name }}</td>
                <td class="z-mono">{{ row.from }}</td>
                <td>
                  <div class="z-cluster">
                    <z-badge [status]="row.state.badge" dot>{{ row.state.text }}</z-badge>
                    @if (row.message) {
                      <span class="body-sm z-muted">{{ row.message }}</span>
                    }
                  </div>
                </td>
                <td>
                  @if (row.jobId) {
                    <button
                      zBtn="ghost"
                      size="sm"
                      type="button"
                      [attr.aria-label]="R.anzeigen(row.name)"
                      (click)="shown.set(row.jobId)"
                    >
                      {{ R.verlauf }}
                    </button>
                  }
                </td>
              </tr>
            }
          </tbody>
        </table>
      </z-table-container>
    </z-panel>
    @if (shown(); as jobId) {
      <app-job-progress
        [jobId]="jobId"
        [canWrite]="canWrite()"
        (finished)="poll()"
        (closed)="shown.set(undefined)"
      />
    }
  `,
  host: { class: 'z-stack' },
})
export class AgentUpdateResults {
  /** The answer of UpdateAgents. */
  readonly result = input.required<UpdateAgentsResponse>();
  /** True if the user may cancel jobs. */
  readonly canWrite = input(false);
  /** Emitted when the user closes the result. */
  readonly closed = output<void>();
  /** Emitted once when every job of the result reached a final state. */
  readonly finished = output<void>();

  private readonly api = inject(UpdatesApi);
  private readonly locale = inject(APP_SETTINGS).locale;
  private readonly settings = inject(UPDATES_SETTINGS);
  private readonly pendingTasks = inject(PendingTasks);
  protected readonly R = TEXTE.updates.agent.ergebnis;

  private readonly jobs = signal<ReadonlyMap<string, Job>>(new Map());
  /** Job whose live progress is shown. */
  protected readonly shown = signal<string | undefined>(undefined);
  private polling = false;
  /** A poll was requested while one ran (e.g. for a new result); run it afterwards. */
  private pollAgain = false;
  private reported: UpdateAgentsResponse | undefined;

  protected readonly rows = computed(() =>
    toAgentResultRows(this.result(), this.jobs(), this.locale),
  );

  /** Job ids that may still change. */
  private readonly open = computed(() =>
    this.result()
      .targets.map((t) => t.jobId)
      .filter((id) => id && !isFinalState(this.jobs().get(id)?.state ?? JobState.UNSPECIFIED)),
  );

  constructor() {
    effect(() => {
      const res = this.result();
      untracked(() => {
        this.jobs.set(new Map());
        const ids = res.targets.map((t) => t.jobId).filter((id) => id);
        this.shown.set(ids.length === 1 ? ids[0] : undefined);
        void this.poll();
      });
    });
    effect(() => {
      const res = this.result();
      const done = this.open().length === 0 && this.jobs().size > 0;
      if (done && this.reported !== res) {
        this.reported = res;
        untracked(() => this.finished.emit());
      }
    });
    const ms = this.settings.agentUpdate.statusPollMs;
    if (ms > 0) {
      const timer = setInterval(() => void this.poll(), ms);
      inject(DestroyRef).onDestroy(() => clearInterval(timer));
    }
  }

  /** Loads the jobs that are not final yet; failures keep the last known state. */
  async poll(): Promise<void> {
    if (this.polling) {
      this.pollAgain = true;
      return;
    }
    const ids = this.open();
    if (ids.length === 0) {
      return;
    }
    this.polling = true;
    const res = this.result();
    const done = this.pendingTasks.add();
    try {
      const results = await runLimited(ids, this.settings.bulkRefreshConcurrency, (id) =>
        this.api.getJob(id),
      );
      // A new result arrived meanwhile: these jobs belong to the old one.
      if (res === this.result()) {
        const next = new Map(this.jobs());
        for (const r of results) {
          if (r.ok) {
            next.set(r.value.id, r.value);
          }
        }
        this.jobs.set(next);
      }
    } finally {
      this.polling = false;
      done();
    }
    if (this.pollAgain) {
      this.pollAgain = false;
      await this.poll();
    }
  }
}
