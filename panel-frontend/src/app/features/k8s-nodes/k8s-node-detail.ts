import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  inject,
  input,
  linkedSignal,
  output,
  resource,
  signal,
} from '@angular/core';
import { RouterLink } from '@angular/router';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialog,
  ZEmptyState,
  ZIcon,
  ZMetric,
  ZMetrics,
  ZNum,
  ZPagination,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZSpecList,
  ZTable,
  ZTableContainer,
  ZTooltip,
  type ZSpecItem,
} from 'zenit-ui';
import type { K8sNodeItem } from '../../../gen/zenitdeck/api/v1/k8snodes_pb';
import { Session } from '../../core/auth/session';
import { formatDateTime, formatNumber, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { onVisibleInterval } from '../../core/visibility';
import { K8sNodesApi } from './k8s-nodes-api';
import { K8S_NODES_SETTINGS } from './k8s-nodes-settings';
import { LabelsDialog, type LabelsDialogData, type LabelsDialogResult } from './labels-dialog';
import { NodeActions } from './node-actions';
import { nodeError } from './node-errors';
import {
  cpuUsage,
  drainImpact,
  formatTaint,
  memoryUsage,
  nodeStatusView,
  rolesText,
  splitLabels,
  toConditionRows,
  toPodRows,
} from './node-view';
import { TaintsDialog, type TaintsDialogData, type TaintsDialogResult } from './taints-dialog';
import { TEXTE } from '../../i18n/texte';

/** A figure of the overview row. */
interface MetricView {
  readonly label: string;
  readonly value: string;
  readonly sub: string;
  readonly percent: number | null;
}

/**
 * Detail of one Kubernetes node: state, usage and facts, the conditions,
 * labels and taints (with editors for operators) and the pods scheduled on
 * the node. Actions: cordon/uncordon and drain (dialog with job progress).
 *
 * Standalone, so it is used both inline in {@link K8sNodesTab} (with a
 * "back" button, `back` output) and by the route page `K8sNodePage`.
 * Readonly clusters (agent mode readonly) and readers see no actions.
 */
@Component({
  selector: 'app-k8s-node-detail',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyState,
    ZIcon,
    ZMetric,
    ZMetrics,
    ZNum,
    ZPagination,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZSpecList,
    ZTable,
    ZTableContainer,
    ZTooltip,
  ],
  templateUrl: './k8s-node-detail.html',
})
export class K8sNodeDetail {
  readonly clusterId = input.required<string>();
  readonly nodeName = input.required<string>();
  /** Shows the "back to the list" button (inline use). */
  readonly showBack = input(true);
  /** The user wants to go back to the list. */
  readonly back = output<void>();

  private readonly api = inject(K8sNodesApi);
  private readonly actions = inject(NodeActions);
  private readonly dialog = inject(ZDialog);
  private readonly session = inject(Session);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly settings = inject(K8S_NODES_SETTINGS);

  protected readonly T = TEXTE.k8sNodes;
  protected readonly D = TEXTE.k8sNodes.detail;
  private readonly nodeKey = computed(() => `${this.clusterId()}:${this.nodeName()}`);
  protected readonly busy = linkedSignal({
    source: this.nodeKey,
    computation: () => false,
  });
  protected readonly podPage = linkedSignal({
    source: this.nodeKey,
    computation: () => 1,
  });
  private readonly now = signal(new Date());
  /** Node returned by an action, shown until the next load. */
  private readonly updated = linkedSignal<string, K8sNodeItem | undefined>({
    source: this.nodeKey,
    computation: () => undefined,
  });

  private destroyed = false;
  private dataSeq = 0;
  private actionSeq = 0;

  protected readonly data = resource({
    params: () => ({ clusterId: this.clusterId(), name: this.nodeName() }),
    loader: async ({ params, abortSignal }) => {
      const seq = ++this.dataSeq;
      const key = `${params.clusterId}:${params.name}`;
      const res = await this.api.getNode(params.clusterId, params.name, abortSignal);
      if (abortSignal.aborted || this.destroyed || seq !== this.dataSeq || key !== this.nodeKey()) {
        throw abortSignal.reason ?? new DOMException('Aborted', 'AbortError');
      }
      this.now.set(new Date());
      this.updated.set(undefined);
      return res;
    },
  });

  protected readonly node = computed(
    () => this.updated() ?? (this.data.hasValue() ? this.data.value().node : undefined),
  );
  protected readonly readonly = computed(() => this.data.hasValue() && this.data.value().readonly);
  protected readonly canChange = computed(() => this.session.canWrite() && !this.readonly());
  protected readonly status = computed(() => {
    const n = this.node();
    return n ? nodeStatusView(n) : undefined;
  });

  protected readonly metrics = computed<MetricView[]>(() => {
    const n = this.node();
    if (!n) {
      return [];
    }
    const cpu = cpuUsage(n, this.locale);
    const mem = memoryUsage(n, this.locale);
    const podsMax = Number(n.allocatable?.pods ?? 0n);
    return [
      {
        label: this.T.spalten.cpu,
        value: cpu?.text ?? this.T.ohneMetriken,
        sub: cpu?.sub ?? '',
        percent: cpu?.percent ?? null,
      },
      {
        label: this.T.spalten.ram,
        value: mem?.text ?? this.T.ohneMetriken,
        sub: mem?.sub ?? '',
        percent: mem?.percent ?? null,
      },
      {
        label: this.D.pods,
        value: this.D.podsWert(this.pods().length || n.podCount, podsMax),
        sub: '',
        percent: podsMax > 0 ? ((this.pods().length || n.podCount) / podsMax) * 100 : null,
      },
    ];
  });

  protected readonly facts = computed<ZSpecItem[]>(() => {
    const n = this.node();
    if (!n) {
      return [];
    }
    const created = toDate(n.createdAt);
    const addresses = [n.internalIp, n.externalIp].filter((a) => a).join(', ');
    const items: ZSpecItem[] = [
      { term: this.T.spalten.rollen, value: rolesText(n.roles) },
      { term: this.D.kubelet, value: n.kubeletVersion || this.T.unbekannt, mono: true },
      { term: this.D.betriebssystem, value: n.osImage || this.T.unbekannt },
      { term: this.D.kernel, value: n.kernelVersion || this.T.unbekannt, mono: true },
      { term: this.D.runtime, value: n.containerRuntimeVersion || this.T.unbekannt, mono: true },
      { term: this.D.architektur, value: n.architecture || this.T.unbekannt },
      { term: this.D.adressen, value: addresses || this.T.unbekannt, mono: true },
      { term: this.D.podCidr, value: n.podCidr || this.T.unbekannt, mono: true },
    ];
    if (created) {
      items.push({ term: this.D.erstellt, value: formatDateTime(created, this.locale) });
    }
    if (n.allocatable) {
      items.push({
        term: this.T.spalten.cpu,
        value: this.T.kerne(formatNumber(n.allocatable.cpuCores, this.locale)),
      });
    }
    return items;
  });

  protected readonly conditions = computed(() =>
    toConditionRows(this.node()?.conditions ?? [], this.now(), this.locale),
  );
  protected readonly labels = computed(() => {
    const n = this.node();
    const split = splitLabels(n?.labels ?? {}, this.settings.labels);
    return [...split.editable, ...split.protectedLabels];
  });
  protected readonly taints = computed(() =>
    (this.node()?.taints ?? []).map((t) => ({ text: formatTaint(t), protected: t.protected })),
  );
  protected readonly pods = computed(() =>
    this.data.hasValue() ? toPodRows(this.data.value().pods, this.now(), this.locale) : [],
  );
  protected readonly pagedPods = computed(() => {
    const size = this.settings.podsPageSize;
    const start = (this.podPage() - 1) * size;
    return this.pods().slice(start, start + size);
  });

  protected readonly loadError = computed(() => {
    const err = this.data.error();
    return err ? nodeError(err) : undefined;
  });

  constructor() {
    const destroyRef = inject(DestroyRef);
    onVisibleInterval(
      this.settings.detailRefreshMs,
      () => {
        if (!this.data.isLoading() && !this.busy()) {
          this.data.reload();
        }
      },
      { destroyRef },
    );
    destroyRef.onDestroy(() => {
      this.destroyed = true;
      this.dataSeq++;
      this.actionSeq++;
    });
  }

  protected reload(): void {
    this.data.reload();
  }

  protected async cordon(): Promise<void> {
    const clusterId = this.clusterId();
    const nodeName = this.nodeName();
    await this.run(clusterId, nodeName, () => this.actions.cordon(clusterId, nodeName));
  }

  protected async uncordon(): Promise<void> {
    const clusterId = this.clusterId();
    const nodeName = this.nodeName();
    await this.run(clusterId, nodeName, () => this.actions.uncordon(clusterId, nodeName));
  }

  protected async drain(): Promise<void> {
    const clusterId = this.clusterId();
    const nodeName = this.nodeName();
    const pods = this.data.hasValue() ? this.data.value().pods : [];
    await this.run(clusterId, nodeName, async () => {
      const jobId = await this.actions.drain(clusterId, nodeName, drainImpact(pods));
      return jobId ? undefined : false;
    });
  }

  protected async editLabels(): Promise<void> {
    const n = this.node();
    if (!n) {
      return;
    }
    const clusterId = this.clusterId();
    const nodeName = this.nodeName();
    const key = `${clusterId}:${nodeName}`;
    const ref = this.dialog.open<LabelsDialogResult, LabelsDialogData>(LabelsDialog, {
      data: { clusterId, nodeName: n.name, labels: n.labels },
    });
    const node = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (node && !this.destroyed && this.nodeKey() === key) {
      this.updated.set(node);
    }
  }

  protected async editTaints(): Promise<void> {
    const n = this.node();
    if (!n) {
      return;
    }
    const clusterId = this.clusterId();
    const nodeName = this.nodeName();
    const key = `${clusterId}:${nodeName}`;
    const ref = this.dialog.open<TaintsDialogResult, TaintsDialogData>(TaintsDialog, {
      data: { clusterId, nodeName: n.name, taints: n.taints },
    });
    const node = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (node && !this.destroyed && this.nodeKey() === key) {
      this.updated.set(node);
    }
  }

  /** Runs an action; an updated node is shown at once, then the detail reloads. */
  private async run(
    clusterId: string,
    nodeName: string,
    action: () => Promise<K8sNodeItem | undefined | false>,
  ): Promise<void> {
    const key = `${clusterId}:${nodeName}`;
    const seq = ++this.actionSeq;
    this.busy.set(true);
    try {
      const result = await action();
      if (this.destroyed || this.nodeKey() !== key || seq !== this.actionSeq || result === false) {
        return;
      }
      if (result) {
        this.updated.set(result);
      }
      this.data.reload();
    } finally {
      if (!this.destroyed && this.nodeKey() === key && seq === this.actionSeq) {
        this.busy.set(false);
      }
    }
  }
}
