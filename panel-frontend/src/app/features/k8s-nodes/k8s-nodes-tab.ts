import { CdkMenuTrigger } from '@angular/cdk/menu';
import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  inject,
  input,
  linkedSignal,
  resource,
  signal,
} from '@angular/core';
import { RouterLink } from '@angular/router';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZEmptyState,
  ZIcon,
  ZInput,
  ZInputGroup,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZTooltip,
  Z_MENU,
} from 'zenit-ui';
import { Session } from '../../core/auth/session';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { onVisibleInterval } from '../../core/visibility';
import { PhUsageMeter } from '../../placeholders/usage-meter/usage-meter';
import { K8sNodeDetail } from './k8s-node-detail';
import { K8sNodesApi } from './k8s-nodes-api';
import { K8S_NODES_SETTINGS } from './k8s-nodes-settings';
import { NodeActions } from './node-actions';
import { nodeError } from './node-errors';
import { filterNodeRows, toNodeRows, type NodeRow } from './node-view';
import { TEXTE } from '../../i18n/texte';

/**
 * Tab "Nodes" of the Kubernetes cluster detail (embed as
 * `<app-k8s-nodes-tab [clusterId]="id()" />` in a `z-tab-panel`).
 *
 * Table of the nodes with roles, ready state and unhealthy conditions,
 * kubelet version, CPU and memory usage against allocatable (metrics.k8s.io),
 * the linked ZenitDeck server (link to its detail page) and whether the node
 * is schedulable. Operators cordon, uncordon and drain nodes, unless the
 * cluster runs in mode readonly. "Details" opens the node detail inline;
 * the standalone route `kubernetes/:id/nodes/:node` shows the same view.
 */
@Component({
  selector: 'app-k8s-nodes-tab',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    CdkMenuTrigger,
    K8sNodeDetail,
    PhUsageMeter,
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyState,
    ZIcon,
    ZInput,
    ZInputGroup,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZTable,
    ZTableContainer,
    ZTooltip,
    Z_MENU,
  ],
  templateUrl: './k8s-nodes-tab.html',
})
export class K8sNodesTab {
  /** Id of the Kubernetes cluster. */
  readonly clusterId = input.required<string>();

  private readonly api = inject(K8sNodesApi);
  private readonly actions = inject(NodeActions);
  private readonly session = inject(Session);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly settings = inject(K8S_NODES_SETTINGS);

  protected readonly T = TEXTE.k8sNodes;
  protected readonly skeletonRows = [1, 2, 3];
  protected readonly filter = signal('');
  /** Node shown in the inline detail; empty shows the table. */
  protected readonly selected = linkedSignal({
    source: this.clusterId,
    computation: () => '',
  });
  /** Node with a running action. */
  protected readonly busyNode = linkedSignal({
    source: this.clusterId,
    computation: () => '',
  });

  private destroyed = false;
  private nodesSeq = 0;
  private actionSeq = 0;

  protected readonly nodes = resource({
    params: () => ({ clusterId: this.clusterId() }),
    loader: async ({ params, abortSignal }) => {
      const seq = ++this.nodesSeq;
      const res = await this.api.listNodes(params.clusterId, abortSignal);
      if (
        this.destroyed ||
        abortSignal.aborted ||
        seq !== this.nodesSeq ||
        this.clusterId() !== params.clusterId
      ) {
        throw abortSignal.reason ?? new DOMException('Aborted', 'AbortError');
      }
      return res;
    },
  });

  protected readonly readonly = computed(
    () => this.nodes.hasValue() && this.nodes.value().readonly,
  );
  protected readonly canChange = computed(() => this.session.canWrite() && !this.readonly());
  protected readonly rows = computed<NodeRow[]>(() =>
    this.nodes.hasValue() ? toNodeRows(this.nodes.value().nodes, this.locale) : [],
  );
  protected readonly visibleRows = computed(() => filterNodeRows(this.rows(), this.filter()));
  protected readonly subtitle = computed(() => {
    const rows = this.rows();
    return rows.length > 0
      ? this.T.untertitel(rows.length, rows.filter((r) => r.status.badge === 'success').length)
      : '';
  });
  protected readonly metricsMissing = computed(
    () => this.nodes.hasValue() && !this.nodes.value().metricsAvailable && this.rows().length > 0,
  );
  protected readonly metricsError = computed(() =>
    this.nodes.hasValue() ? this.nodes.value().metricsError : '',
  );
  protected readonly loadError = computed(() => {
    const err = this.nodes.error();
    return err ? nodeError(err) : undefined;
  });

  constructor() {
    const stopRefresh = onVisibleInterval(this.settings.listRefreshMs, () => {
      if (!this.nodes.isLoading() && !this.selected()) {
        this.nodes.reload();
      }
    });
    inject(DestroyRef).onDestroy(() => {
      this.destroyed = true;
      this.nodesSeq++;
      this.actionSeq++;
      stopRefresh();
    });
  }

  protected reload(): void {
    this.nodes.reload();
  }

  protected setFilter(event: Event): void {
    this.filter.set((event.target as HTMLInputElement).value);
  }

  protected open(name: string): void {
    this.selected.set(name);
  }

  protected back(): void {
    this.selected.set('');
    this.nodes.reload();
  }

  protected async cordon(row: NodeRow): Promise<void> {
    const clusterId = this.clusterId();
    await this.run(clusterId, row.name, () => this.actions.cordon(clusterId, row.name));
  }

  protected async uncordon(row: NodeRow): Promise<void> {
    const clusterId = this.clusterId();
    await this.run(clusterId, row.name, () => this.actions.uncordon(clusterId, row.name));
  }

  protected async drain(row: NodeRow): Promise<void> {
    const clusterId = this.clusterId();
    await this.run(clusterId, row.name, async () => {
      const jobId = await this.actions.drain(clusterId, row.name);
      return jobId || false;
    });
  }

  private async run(
    clusterId: string,
    name: string,
    action: () => Promise<unknown>,
  ): Promise<void> {
    const seq = ++this.actionSeq;
    this.busyNode.set(name);
    try {
      const result = await action();
      if (this.destroyed || this.clusterId() !== clusterId || seq !== this.actionSeq) {
        return;
      }
      if (result !== false) {
        this.nodes.reload();
      }
    } finally {
      if (!this.destroyed && seq === this.actionSeq) {
        this.busyNode.set('');
      }
    }
  }
}
