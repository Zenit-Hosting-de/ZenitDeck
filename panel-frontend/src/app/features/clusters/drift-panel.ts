import {
  ChangeDetectionStrategy,
  Component,
  computed,
  effect,
  inject,
  input,
  output,
  resource,
  signal,
  untracked,
} from '@angular/core';
import { Router, RouterLink } from '@angular/router';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialog,
  ZEmptyAction,
  ZEmptyState,
  ZIcon,
  ZNum,
  ZPanel,
  ZPanelActions,
  ZSegment,
  ZTable,
  ZTableContainer,
  ZToast,
  ZTooltip,
  type ZSegmentOption,
} from 'zenit-ui';
import type { ConfigItem, Rollout } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { JobState } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { injectJobWatch } from '../updates/inject-job-watch';
import { apiError, apiErrorText } from '../rollouts/api-errors';
import { filterDriftRows, toDriftRows, type DriftFilter } from './cluster-rows';
import { ClustersApi } from './clusters-api';
import { kindLabel } from './config-kinds';
import { ReconcileDialog, type ReconcileDialogData } from './reconcile-dialog';
import { TEXTE } from '../../i18n/texte';

/**
 * Drift report of a cluster: summary, a filter (all, drift, errors) and the
 * table with the state per item and member, differences as "Soll / Ist".
 * Operators start a drift check (job, progress shown live through the job
 * engine) and "Angleichen", which opens the reconcile dialog and then the
 * rollout page.
 */
@Component({
  selector: 'app-drift-panel',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyAction,
    ZEmptyState,
    ZIcon,
    ZNum,
    ZPanel,
    ZPanelActions,
    ZSegment,
    ZTable,
    ZTableContainer,
    ZTooltip,
  ],
  templateUrl: './drift-panel.html',
  styles: `
    .diffs {
      margin: 0;
      padding-inline-start: var(--space-4);
    }
  `,
})
export class DriftPanel {
  readonly clusterId = input.required<string>();
  readonly clusterName = input.required<string>();
  /** The cluster's configuration items (for the reconcile dialog). */
  readonly items = input<readonly ConfigItem[]>([]);
  /** Operator or higher. */
  readonly canWrite = input(false);
  /** Emitted after a finished drift check, so health figures can be reloaded. */
  readonly changed = output<void>();

  private readonly api = inject(ClustersApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly router = inject(Router);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly job = injectJobWatch();

  protected readonly T = TEXTE.cluster.drift;
  protected readonly kind = kindLabel;
  protected readonly retryLabel = TEXTE.cluster.erneutLaden;
  protected readonly filterOptions: ZSegmentOption[] = [
    { value: 'all', label: TEXTE.cluster.drift.ansicht.alle },
    { value: 'drift', label: TEXTE.cluster.drift.ansicht.abweichung },
    { value: 'error', label: TEXTE.cluster.drift.ansicht.fehler },
  ];
  protected readonly filter = signal<string>('all');
  protected readonly starting = signal(false);
  protected readonly checking = signal(false);

  protected readonly report = resource({
    params: () => ({ id: this.clusterId() }),
    loader: ({ params, abortSignal }) => this.api.getDriftReport(params.id, abortSignal),
  });

  private readonly allRows = computed(() =>
    this.report.hasValue() ? toDriftRows(this.report.value().entries, this.locale) : [],
  );
  protected readonly rows = computed(() =>
    filterDriftRows(this.allRows(), this.filter() as DriftFilter),
  );
  protected readonly summary = computed(() => {
    if (!this.report.hasValue()) {
      return '';
    }
    const r = this.report.value();
    return this.T.zusammenfassung(r.inSync, r.outOfSync, r.errors, r.unchecked);
  });
  protected readonly hasDrift = computed(() => this.allRows().some((r) => r.state !== 'inSync'));
  protected readonly loadError = computed(() => {
    const err = this.report.error();
    return err ? apiError(err) : undefined;
  });

  /** Progress line of a running check. */
  protected readonly progress = computed(() => {
    if (!this.checking()) {
      return '';
    }
    const percent = this.job.percent();
    return percent >= 0
      ? this.T.pruefungFortschritt(percent, this.job.message())
      : this.T.pruefungLaeuft;
  });

  constructor() {
    effect(() => {
      if (!this.job.finished() || !untracked(this.checking)) {
        return;
      }
      untracked(() => {
        this.checking.set(false);
        if (this.job.state() === JobState.SUCCEEDED) {
          this.toast.success(this.T.pruefungFertig);
        } else {
          const msg = this.job.job()?.error || this.job.message();
          this.toast.error(msg ? `${this.T.pruefungFehler} ${msg}` : this.T.pruefungFehler);
        }
        this.report.reload();
        this.changed.emit();
      });
    });
  }

  protected reload(): void {
    if (!this.report.isLoading()) {
      this.report.reload();
    }
  }

  async check(): Promise<void> {
    if (this.starting() || this.checking()) {
      return;
    }
    this.starting.set(true);
    try {
      const jobId = await this.api.checkDrift(this.clusterId());
      this.checking.set(true);
      this.job.start(jobId);
      this.toast.info(this.T.gestartet);
    } catch (err) {
      this.toast.error(apiErrorText(err), { title: this.T.aktionFehlerTitel });
    } finally {
      this.starting.set(false);
    }
  }

  async reconcile(): Promise<void> {
    const ref = this.dialog.open<Rollout, ReconcileDialogData>(ReconcileDialog, {
      data: {
        clusterId: this.clusterId(),
        clusterName: this.clusterName(),
        items: this.items(),
        hasDrift: this.hasDrift(),
      },
    });
    const rollout = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (rollout) {
      this.toast.success(TEXTE.cluster.angleichenDialog.gestartet);
      void this.router.navigate(['/rollouts', rollout.id]);
    }
  }
}
