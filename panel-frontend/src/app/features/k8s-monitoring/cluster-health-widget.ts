import { ChangeDetectionStrategy, Component, DestroyRef, computed, inject, input, resource } from '@angular/core';
import { ZBadge, ZSkeleton } from 'zenit-ui';
import { K8sHealthState } from '../../../gen/zenitdeck/api/v1/k8smonitoring_pb';
import { onVisibleInterval } from '../../core/visibility';
import { K8sMonitoringApi } from './k8s-monitoring-api';
import { K8S_MONITORING_SETTINGS } from './k8s-monitoring-settings';
import { healthStateView, kindText } from './monitoring-view';
import { TEXTE } from '../../i18n/texte';

/**
 * Compact health of one cluster for a table cell of the cluster list
 * (`features/kubernetes/k8s-cluster-list.html`):
 * `<app-k8s-cluster-health [clusterId]="row.id" [clusterName]="row.name" />`.
 *
 * Shows the health state as a badge and the number of problems (counts per
 * kind in the title attribute). Loads `GetClusterHealth` once and then
 * every `widgetRefreshMs` (one unary call per row, no stream). A failed call
 * shows a neutral "nicht verfügbar" instead of an error, so one cluster
 * cannot break the list.
 */
@Component({
  selector: 'app-k8s-cluster-health',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZBadge, ZSkeleton],
  host: { class: 'z-cluster' },
  template: `
    @if (view(); as v) {
      <span class="z-visually-hidden">{{ v.label }}</span>
      <z-badge [status]="v.badge" dot aria-hidden="true" data-testid="k8s-cluster-health">{{
        v.text
      }}</z-badge>
      @if (v.problems) {
        <span class="caption z-subtle" [title]="v.detail">{{ v.problems }}</span>
      }
    } @else if (health.error()) {
      <z-badge data-testid="k8s-cluster-health">{{ T.widget.nichtVerfuegbar }}</z-badge>
    } @else {
      <z-skeleton width="72px" />
    }
  `,
})
export class ClusterHealthWidget {
  readonly clusterId = input.required<string>();
  /** Used in the accessible name. */
  readonly clusterName = input('');

  private readonly api = inject(K8sMonitoringApi);
  private readonly settings = inject(K8S_MONITORING_SETTINGS);
  protected readonly T = TEXTE.k8sMonitoring;

  protected readonly health = resource({
    params: () => ({ clusterId: this.clusterId() }),
    loader: ({ params, abortSignal }) => this.api.getHealth(params.clusterId, abortSignal),
  });

  protected readonly view = computed(() => {
    if (!this.health.hasValue()) {
      return undefined;
    }
    const h = this.health.value();
    const state = healthStateView(h.state);
    const known = h.state !== K8sHealthState.UNKNOWN && h.state !== K8sHealthState.UNSPECIFIED;
    return {
      ...state,
      label: this.T.widget.label(this.clusterName() || h.clusterName, state.text),
      problems: known ? this.T.widget.probleme(h.problemsTotal) : '',
      detail: h.problemCounts
        .filter((c) => c.count > 0)
        .map((c) => `${kindText(c.kind)}: ${c.count}`)
        .join(', '),
    };
  });

  constructor() {
    onVisibleInterval(
      this.settings.widgetRefreshMs,
      () => {
        if (!this.health.isLoading()) {
          this.health.reload();
        }
      },
      { destroyRef: inject(DestroyRef) },
    );
  }
}
