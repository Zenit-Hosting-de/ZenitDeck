import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  effect,
  inject,
  input,
  resource,
  signal,
  untracked,
} from '@angular/core';
import { FormField, form } from '@angular/forms/signals';
import { RouterLink } from '@angular/router';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZEmptyState,
  ZField,
  ZMetric,
  ZMetrics,
  ZNum,
  ZPanel,
  ZPanelActions,
  ZSelect,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZTooltip,
} from 'zenit-ui';
import { K8sMetricScope } from '../../../gen/zenitdeck/api/v1/k8smonitoring_pb';
import { errorMessage } from '../../core/api/errors';
import { formatTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { onVisibleInterval } from '../../core/visibility';
import { PhTimeseriesChart } from '../../placeholders/timeseries-chart/timeseries-chart';
import { injectHealthWatch } from './health-watch';
import { K8sMonitoringApi } from './k8s-monitoring-api';
import { K8S_MONITORING_SETTINGS } from './k8s-monitoring-settings';
import {
  CHARTS,
  chartFields,
  chartSeries,
  healthStateView,
  kindOptions,
  rangeOf,
  summaryMetrics,
  toCertificateRows,
  toProblemRows,
} from './monitoring-view';
import { TEXTE } from '../../i18n/texte';

/**
 * Tab "Monitoring" of the Kubernetes cluster detail (embed as
 * `<app-k8s-monitoring-tab [clusterId]="id()" />` in a `z-tab-panel`).
 *
 * - Health summary (`z-metrics`): overall state, nodes, pods, CPU and memory
 *   against allocatable, pending PVCs, warning events per minute; live via
 *   `WatchClusterHealth` (falls back to polling `GetClusterHealth`).
 * - Problems: crashlooping pods, not ready nodes, pending PVCs, warning
 *   events, … from `ListProblems`, reloaded whenever a new collection
 *   arrives; links into the node detail and, once registered, the explorer
 *   (`explorer` in the settings).
 * - Certificates with their expiry.
 * - Usage charts over a selectable range (`QueryClusterMetrics`, cluster
 *   scope) with the time-series placeholder of the server metrics overview.
 */
@Component({
  selector: 'app-k8s-monitoring-tab',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    PhTimeseriesChart,
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyState,
    ZField,
    ZMetric,
    ZMetrics,
    ZNum,
    ZPanel,
    ZPanelActions,
    ZSelect,
    ZSkeleton,
    ZTable,
    ZTableContainer,
    ZTooltip,
  ],
  templateUrl: './k8s-monitoring-tab.html',
  styles: `
    .k8s-mon-charts {
      display: grid;
      gap: var(--space-6) var(--space-5);
      grid-template-columns: repeat(auto-fit, minmax(min(100%, 32rem), 1fr));
    }
  `,
})
export class K8sMonitoringTab {
  /** Id of the Kubernetes cluster. */
  readonly clusterId = input.required<string>();

  private readonly api = inject(K8sMonitoringApi);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly settings = inject(K8S_MONITORING_SETTINGS);
  protected readonly watch = injectHealthWatch();

  protected readonly T = TEXTE.k8sMonitoring;
  protected readonly historyRefreshSeconds = Math.round(this.settings.historyRefreshMs / 1000);
  protected readonly rangeOptions = this.settings.historyRanges.map((value) => ({
    value,
    label: TEXTE.k8sMonitoring.verlauf.zeitraeume[value] ?? value,
  }));
  protected readonly filterModel = signal({ kind: '', range: this.settings.defaultHistoryRange });
  protected readonly filterForm = form(this.filterModel);

  protected readonly health = this.watch.health;
  protected readonly state = computed(() => {
    const h = this.health();
    return h ? healthStateView(h.state) : undefined;
  });
  protected readonly metrics = computed(() => {
    const h = this.health();
    return h ? summaryMetrics(h, this.locale) : [];
  });
  protected readonly certificates = computed(() => {
    const h = this.health();
    return h ? toCertificateRows(h, this.locale) : [];
  });
  protected readonly checkedAt = computed(() => {
    const at = toDate(this.health()?.checkedAt);
    return at ? this.T.zusammenfassung.geprueft(formatTime(at, this.locale, false)) : '';
  });
  protected readonly liveText = computed(() => {
    switch (this.watch.mode()) {
      case 'live':
        return { badge: 'success' as const, text: this.T.live.live };
      case 'connecting':
        return { badge: 'info' as const, text: this.T.live.verbinden };
      case 'reconnecting':
        return {
          badge: 'warning' as const,
          text: this.T.live.neuVerbinden(Math.ceil(this.watch.retryInMs() / 1000)),
        };
      case 'polling':
        return { badge: 'neutral' as const, text: this.T.live.abfrage };
      default:
        return { badge: 'neutral' as const, text: this.T.live.gestoppt };
    }
  });
  protected readonly watchError = computed(() => {
    const err = this.watch.error();
    return err && !this.health() ? errorMessage(err) : '';
  });

  /** Time of the newest collection; ListProblems reloads when it changes. */
  private readonly collection = computed(() => {
    const at = toDate(this.health()?.checkedAt);
    return at ? at.getTime() : 0;
  });

  protected readonly problems = resource({
    params: () => ({ clusterId: this.clusterId(), at: this.collection() }),
    loader: async ({ params, abortSignal }) => {
      const res = await this.api.listProblems(params.clusterId, abortSignal);
      return { res, now: new Date() };
    },
  });
  protected readonly problemRows = computed(() =>
    this.problems.hasValue()
      ? toProblemRows(
          this.problems.value().res.problems,
          this.clusterId(),
          this.settings,
          this.problems.value().now,
          this.locale,
        )
      : [],
  );
  protected readonly kindFilter = computed(() => kindOptions(this.problemRows()));
  protected readonly visibleProblems = computed(() => {
    const kind = this.filterModel().kind;
    return kind ? this.problemRows().filter((r) => r.kind === kind) : this.problemRows();
  });
  protected readonly hiddenProblems = computed(() => {
    if (!this.problems.hasValue()) {
      return 0;
    }
    const total = this.problems.value().res.problems.length;
    return Math.max(0, total - this.problemRows().length);
  });
  protected readonly truncated = computed(
    () => this.problems.hasValue() && this.problems.value().res.truncated,
  );
  protected readonly problemsError = computed(() => {
    const err = this.problems.error();
    return err ? errorMessage(err) : '';
  });

  private readonly historyTick = signal(0);
  protected readonly history = resource({
    params: () => ({
      clusterId: this.clusterId(),
      range: this.filterModel().range,
      tick: this.historyTick(),
    }),
    loader: async ({ params, abortSignal }) => {
      const range = rangeOf(params.range, new Date(), this.settings.rangeSeconds);
      const res = await this.api.queryMetrics(
        {
          clusterId: params.clusterId,
          from: range.from,
          to: range.to,
          scope: K8sMetricScope.CLUSTER,
          fields: chartFields(),
        },
        abortSignal,
      );
      return {
        range,
        truncated: res.truncated,
        charts: CHARTS.map((c) => ({ ...c, series: chartSeries(c, res.series) })),
      };
    },
  });
  protected readonly historyError = computed(() => {
    const err = this.history.error();
    return err ? errorMessage(err) : '';
  });

  constructor() {
    effect(() => {
      const id = this.clusterId();
      untracked(() => this.watch.start(id));
    });
    onVisibleInterval(
      this.settings.historyRefreshMs,
      () => {
        if (!this.history.isLoading()) {
          this.historyTick.update((n) => n + 1);
        }
      },
      { destroyRef: inject(DestroyRef) },
    );
  }

  protected restart(): void {
    this.watch.start(this.clusterId());
  }

  protected reloadProblems(): void {
    this.problems.reload();
  }

  protected reloadHistory(): void {
    this.history.reload();
  }
}
