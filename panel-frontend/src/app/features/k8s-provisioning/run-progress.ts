import {
  ChangeDetectionStrategy,
  Component,
  computed,
  DestroyRef,
  effect,
  inject,
  input,
  output,
  untracked,
} from '@angular/core';
import {
  ZAlert,
  ZBadge,
  ZButton,
  ZIcon,
  ZPanel,
  ZPanelActions,
  ZSpecList,
  type ZSpecItem,
} from 'zenit-ui';
import { ProvRunStatus, type ProvRun } from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { formatDateTime, toDate } from '../../core/format';
import { abortableSleep } from '../../core/metrics/live-feed';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { JobProgress } from '../updates/job-progress';
import { K8S_PROVISIONING_SETTINGS } from './k8s-provisioning-settings';
import { operationText, runStatusView } from './plan-model';
import { PlanPreview } from './plan-preview';
import { ProvisioningApi } from './provisioning-api';
import { RunWatch } from './run-watch';
import { TEXTE } from '../../i18n/texte';

/**
 * Live progress of a provisioning run: status, current batch, the steps per
 * batch with their state (polled with GetProvisioningRun) and, once the job
 * exists, the streamed job log of the job engine (the job view of the
 * updates feature, WatchJob). Emits `finished` once with the final run and
 * `closed` when the user closes the view.
 */
@Component({
  selector: 'app-k8s-run-progress',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ZAlert,
    ZBadge,
    ZButton,
    ZIcon,
    ZPanel,
    ZPanelActions,
    ZSpecList,
    PlanPreview,
    JobProgress,
  ],
  template: `
    <div class="z-stack" data-testid="run-progress">
      <z-panel [title]="title()" headingLevel="2" [busy]="watch.loading()">
        <ng-container zPanelActions>
          @if (closable()) {
            <button
              zBtn="ghost"
              iconOnly
              size="sm"
              type="button"
              [attr.aria-label]="V.schliessen"
              (click)="closed.emit()"
            >
              <z-icon name="close" />
            </button>
          }
        </ng-container>
        <div class="z-stack">
          @if (run(); as r) {
            <div class="z-cluster">
              <z-badge [status]="status().badge" dot data-testid="run-status">{{
                status().text
              }}</z-badge>
              @if (batchText()) {
                <span class="body-sm" data-testid="run-batch">{{ batchText() }}</span>
              }
              @if (r.failures > 0) {
                <span class="body-sm z-muted">{{ L.fehlerZaehler(r.failures) }}</span>
              }
            </div>
            @if (outcome(); as o) {
              <z-alert
                [status]="o.status"
                [icon]="o.icon"
                [title]="o.title"
                data-testid="run-outcome"
                >{{ o.detail }}</z-alert
              >
            }
            @if (watch.error(); as e) {
              <z-alert
                [status]="watch.stopped() ? 'danger' : 'warning'"
                icon="sync_problem"
                [title]="L.ladeFehler"
              >
                {{ e.message }}
              </z-alert>
            }
            @if (facts().length > 0) {
              <z-spec-list [items]="facts()" />
            }
            @if (r.plan; as plan) {
              <app-k8s-plan-preview
                [plan]="plan"
                [steps]="plan.steps"
                [currentBatch]="r.status === running ? r.currentBatch : 0"
                [serverNames]="serverNames()"
                [compact]="true"
              />
            }
          } @else if (watch.error(); as e) {
            <z-alert status="danger" icon="error" [title]="L.ladeFehler">{{ e.message }}</z-alert>
          } @else {
            <p class="body-sm z-muted">{{ L.laedt }}</p>
          }
        </div>
      </z-panel>
      @if (jobId()) {
        <app-job-progress [jobId]="jobId()" [canWrite]="canCancel()" (closed)="closed.emit()" />
      }
    </div>
  `,
})
export class RunProgress {
  readonly runId = input.required<string>();
  /** The run as the confirm call returned it, shown until the first load. */
  readonly initialRun = input<ProvRun | undefined>(undefined);
  /** Server id -> name for the step targets. */
  readonly serverNames = input<ReadonlyMap<string, string>>(new Map());
  /** True if the user may cancel the job (operator or admin). */
  readonly canCancel = input(false);
  /** Shows a close button. */
  readonly closable = input(true);
  /** Emitted once with the final run. */
  readonly finished = output<ProvRun>();
  readonly closed = output<void>();

  private readonly api = inject(ProvisioningApi);
  private readonly redirect = inject(AuthRedirect);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly watch = new RunWatch(
    {
      getRun: (id, signal) => this.api.getRun(id, signal),
      sleep: abortableSleep,
      onUnauthenticated: () => this.redirect.sessionExpired(),
    },
    inject(K8S_PROVISIONING_SETTINGS).runPollMs,
  );

  protected readonly L = TEXTE.k8sProvisioning.lauf;
  protected readonly V = TEXTE.k8sProvisioning.verwaltung;
  protected readonly running = ProvRunStatus.RUNNING;

  protected readonly run = computed(() => this.watch.run());
  protected readonly operation = computed(() => operationText(this.run()?.plan?.operation ?? ''));
  protected readonly title = computed(() => this.L.titel(this.operation()));
  protected readonly status = computed(() =>
    runStatusView(this.run()?.status ?? ProvRunStatus.UNSPECIFIED),
  );
  protected readonly jobId = computed(() => this.run()?.jobId ?? '');

  protected readonly batchText = computed(() => {
    const r = this.run();
    const total = r?.plan?.batches ?? 0;
    return r && r.status === ProvRunStatus.RUNNING && r.currentBatch > 0 && total > 0
      ? this.L.aktuellerSchritt(r.currentBatch, total)
      : '';
  });

  protected readonly facts = computed<ZSpecItem[]>(() => {
    const r = this.run();
    if (!r) {
      return [];
    }
    const items: ZSpecItem[] = [];
    const started = toDate(r.startedAt);
    const finished = toDate(r.finishedAt);
    if (r.confirmedBy) {
      items.push({ term: this.L.gestartetVon, value: r.confirmedBy });
    }
    if (started) {
      items.push({ term: this.L.gestartet, value: formatDateTime(started, this.locale) });
    }
    if (finished) {
      items.push({ term: this.L.beendet, value: formatDateTime(finished, this.locale) });
    }
    return items;
  });

  protected readonly outcome = computed(() => {
    const r = this.run();
    const op = this.operation();
    switch (r?.status) {
      case ProvRunStatus.SUCCEEDED:
        return {
          status: 'success' as const,
          icon: 'check_circle',
          title: this.L.erfolg(op),
          detail: '',
        };
      case ProvRunStatus.FAILED:
        return {
          status: 'danger' as const,
          icon: 'error',
          title: this.L.fehlgeschlagen(op),
          detail: r.error,
        };
      case ProvRunStatus.CANCELED:
        return {
          status: 'warning' as const,
          icon: 'cancel',
          title: this.L.abgebrochen(op),
          detail: r.error,
        };
      case ProvRunStatus.EXPIRED:
        return {
          status: 'neutral' as const,
          icon: 'schedule',
          title: this.L.abgelaufenText,
          detail: '',
        };
      default:
        return undefined;
    }
  });

  private reported = '';

  constructor() {
    effect(() => {
      const id = this.runId();
      const initial = this.initialRun();
      untracked(() => {
        this.reported = '';
        this.watch.start(id, initial);
      });
    });
    effect(() => {
      const r = this.run();
      if (r && this.watch.finished() && this.reported !== this.runId()) {
        this.reported = this.runId();
        untracked(() => this.finished.emit(r));
      }
    });
    inject(DestroyRef).onDestroy(() => this.watch.stop());
  }
}
