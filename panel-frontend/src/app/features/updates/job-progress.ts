import {
  ChangeDetectionStrategy,
  Component,
  computed,
  effect,
  inject,
  input,
  output,
  signal,
  untracked,
} from '@angular/core';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZBadge,
  ZButton,
  ZDialog,
  ZIcon,
  ZPanel,
  ZPanelActions,
  ZSpecList,
  ZToast,
  type ZSpecItem,
} from 'zenit-ui';
import { JobState } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { formatDateTime, formatPercent, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { PhLogViewer } from '../../placeholders/log-viewer/log-viewer';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { injectJobWatch } from './inject-job-watch';
import { isCancelable, jobKindText, jobStateView } from './job-view';
import { UpdatesApi } from './updates-api';
import { updatesError } from './updates-errors';
import { UPDATES_SETTINGS } from './updates-settings';
import { TEXTE } from '../../i18n/texte';

/**
 * Live view of one job of the job engine: kind, state badge, progress and
 * the streamed progress lines (WatchJob), with "cancel" for queued or
 * running jobs (`canWrite`). Emits `finished` once with the final state and
 * `closed` when the user closes the view.
 *
 * Generic over the job kind, so the staged rollouts of a later step can show
 * their child jobs with it.
 */
@Component({
  selector: 'app-job-progress',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [PhLogViewer, ZAlert, ZBadge, ZButton, ZIcon, ZPanel, ZPanelActions, ZSpecList],
  template: `
    <z-panel
      [title]="title()"
      headingLevel="3"
      [busy]="watch.mode() === 'connecting'"
      data-testid="job-progress"
    >
      <ng-container zPanelActions>
        @if (canWrite() && cancelable()) {
          <button
            zBtn="secondary"
            size="sm"
            type="button"
            [loading]="canceling()"
            (click)="cancel()"
          >
            <z-icon name="cancel" />{{ T.abbrechen }}
          </button>
        }
        @if (closable()) {
          <button
            zBtn="ghost"
            iconOnly
            size="sm"
            type="button"
            [attr.aria-label]="T.schliessen"
            (click)="closed.emit()"
          >
            <z-icon name="close" />
          </button>
        }
      </ng-container>
      <div class="z-stack">
        <div class="z-cluster">
          <z-badge [status]="stateView().badge" dot data-testid="job-state">{{
            stateView().text
          }}</z-badge>
          @if (watch.mode() === 'live') {
            <z-badge status="info">{{ T.verbunden }}</z-badge>
          }
          @if (progressText(); as progress) {
            <span class="body-sm" data-testid="job-percent"
              >{{ T.fortschritt }}: {{ progress }}</span
            >
          }
          @if (watch.message()) {
            <span class="body-sm z-muted">{{ watch.message() }}</span>
          }
        </div>
        @if (watch.retryInMs() > 0 && watch.error(); as error) {
          <z-alert
            status="warning"
            icon="sync_problem"
            [title]="T.verbindungGetrennt(retrySeconds())"
          >
            {{ error.message }}
          </z-alert>
        } @else if (watch.mode() === 'failed' && watch.error(); as error) {
          <z-alert status="danger" icon="error" [title]="error.message">{{ error.detail }}</z-alert>
        }
        @if (outcome(); as o) {
          <z-alert [status]="o.status" [icon]="o.icon" [title]="o.title">{{ o.detail }}</z-alert>
        }
        @if (facts().length > 0) {
          <z-spec-list [items]="facts()" />
        }
        <app-ph-log-viewer
          [entries]="watch.lines()"
          [label]="T.protokoll"
          [endLabel]="T.zumEnde"
          [emptyText]="T.protokollLeer"
          [maxLines]="maxLines"
          [locale]="locale"
          [priorityNames]="eventNames"
          [showUnit]="false"
          [(follow)]="follow"
        />
      </div>
    </z-panel>
  `,
})
export class JobProgress {
  /** Job to show. */
  readonly jobId = input.required<string>();
  /** True if the user may cancel jobs (operator or admin). */
  readonly canWrite = input(false);
  /** False hides the close button, for pages where the view is the last step. */
  readonly closable = input(true);
  /** Emitted once when the job reached a final state. */
  readonly finished = output<JobState>();
  /** Emitted when the user closes the view. */
  readonly closed = output<void>();

  private readonly api = inject(UpdatesApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly stepUp = inject(StepUp);
  protected readonly locale = inject(APP_SETTINGS).locale;
  protected readonly maxLines = inject(UPDATES_SETTINGS).jobs.maxLines;
  protected readonly watch = injectJobWatch();

  protected readonly T = TEXTE.updates.auftrag;
  protected readonly eventNames = TEXTE.updates.ereignisArten;
  protected readonly follow = signal(true);
  protected readonly canceling = signal(false);

  protected readonly kindText = computed(() => jobKindText(this.watch.job()?.kind ?? ''));
  protected readonly title = computed(() => this.T.titel(this.kindText() || this.T.fortschritt));
  protected readonly stateView = computed(() =>
    jobStateView(this.watch.state(), toDate(this.watch.job()?.runAt), new Date()),
  );
  protected readonly cancelable = computed(() => isCancelable(this.watch.state()));
  protected readonly retrySeconds = computed(() => Math.ceil(this.watch.retryInMs() / 1000));

  protected readonly progressText = computed(() => {
    const percent = this.watch.percent();
    return percent >= 0 && !this.stateView().final ? formatPercent(percent, this.locale) : '';
  });

  /** Scheduled start, attempts and error of the job. */
  protected readonly facts = computed<ZSpecItem[]>(() => {
    const job = this.watch.job();
    if (!job) {
      return [];
    }
    const items: ZSpecItem[] = [];
    const runAt = toDate(job.runAt);
    if (runAt && job.state === JobState.QUEUED && runAt.getTime() > Date.now()) {
      items.push({ term: this.T.geplanterStart, value: formatDateTime(runAt, this.locale) });
    }
    if (job.maxAttempts > 1 && job.attempts > 1) {
      items.push({
        term: this.T.versuch,
        value: this.T.versuchWert(job.attempts, job.maxAttempts),
      });
    }
    return items;
  });

  /** Final result as an alert. */
  protected readonly outcome = computed(() => {
    const state = this.watch.state();
    const kind = this.kindText();
    const error = this.watch.job()?.error ?? '';
    switch (state) {
      case JobState.SUCCEEDED:
        return {
          status: 'success' as const,
          icon: 'check_circle',
          title: this.T.erfolgTitel(kind),
          detail: '',
        };
      case JobState.FAILED:
        return {
          status: 'danger' as const,
          icon: 'error',
          title: this.T.fehlerTitel(kind),
          detail: error,
        };
      case JobState.CANCELED:
        return {
          status: 'warning' as const,
          icon: 'cancel',
          title: this.T.abbruchTitel(kind),
          detail: error,
        };
      default:
        return undefined;
    }
  });

  private reported = '';

  constructor() {
    effect(() => {
      const id = this.jobId();
      untracked(() => {
        this.reported = '';
        this.follow.set(true);
        this.watch.start(id);
      });
    });
    effect(() => {
      const state = this.watch.state();
      const id = this.jobId();
      if (this.stateView().final && this.reported !== id) {
        this.reported = id;
        untracked(() => this.finished.emit(state));
      }
    });
  }

  /** Cancels the job after a confirmation. */
  async cancel(): Promise<void> {
    const id = this.jobId();
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: this.T.abbrechenTitel,
        body: this.T.abbrechenText,
        confirmLabel: this.T.abbrechenBestaetigen,
        cancelLabel: this.T.abbrechenZurueck,
        danger: true,
      }),
      { defaultValue: false },
    );
    if (!confirmed || id !== this.jobId()) {
      return;
    }
    this.canceling.set(true);
    try {
      const job = await this.stepUp.run(() => this.api.cancelJob(id));
      if (id !== this.jobId()) {
        return;
      }
      if (job) {
        this.watch.applyJob(job);
      }
      this.toast.success(this.T.abgebrochen);
    } catch (err) {
      if (!(err instanceof StepUpCanceledError) && id === this.jobId()) {
        this.toast.error(updatesError(err).message, { title: this.T.abbrechenFehler });
      }
    } finally {
      if (id === this.jobId()) {
        this.canceling.set(false);
      }
    }
  }
}
