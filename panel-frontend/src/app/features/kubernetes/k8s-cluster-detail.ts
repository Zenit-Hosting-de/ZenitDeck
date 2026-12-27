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
import { Router, RouterLink } from '@angular/router';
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
  ZPageHeader,
  ZPanel,
  ZSkeleton,
  ZTabGroup,
  ZTabPanel,
  ZTable,
  ZTableContainer,
  ZToast,
  Z_MENU,
} from 'zenit-ui';
import { K8sAgentMode, K8sClusterStatus } from '../../../gen/zenitdeck/api/v1/kubernetes_pb';
import { Session } from '../../core/auth/session';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { VeleroTab } from '../backups/velero-tab';
import { HelmReleasesTab } from '../helm/helm-releases-tab';
import { K8sExplorerTab, type ExplorerFocus } from '../k8s-explorer/k8s-explorer-tab';
import { typeKey } from '../k8s-explorer/resource-types';
import { K8sMonitoringTab } from '../k8s-monitoring/k8s-monitoring-tab';
import { K8sNodesTab } from '../k8s-nodes/k8s-nodes-tab';
import { ClusterProvisioning } from '../k8s-provisioning/cluster-provisioning';
import { apiError, apiErrorText } from '../rollouts/api-errors';
import { CleanupDialog, type CleanupDialogData } from './cleanup-dialog';
import {
  agentSeenText,
  clusterStatusView,
  distributionLabel,
  modeLabel,
  originLabel,
  toNodeRows,
  type NodeRow,
} from './k8s-view';
import { KubeconfigDialog, type KubeconfigDialogData } from './kubeconfig-dialog';
import { KubeconfigTokens } from './kubeconfig-tokens';
import { KubernetesApi } from './kubernetes-api';
import { KUBERNETES_SETTINGS } from './kubernetes-settings';
import { RbacPanel } from './rbac-panel';
import { TEXTE } from '../../i18n/texte';

/** A figure of the health panel. */
interface MetricView {
  readonly label: string;
  readonly value: string;
  readonly sub: string;
}

/** Route segment standing for the core API group in explorer links. */
export const CORE_GROUP_SEGMENT = 'core';
/** Route segment standing for "no namespace" (cluster-wide objects) in explorer links. */
export const NO_NAMESPACE_SEGMENT = '-';

/**
 * Detail page of a Kubernetes cluster (route `/kubernetes/:id`, `id` arrives
 * through `withComponentInputBinding`). Tabs: overview (health, version,
 * agent, nodes with their ZenitDeck servers and link suggestions), nodes,
 * monitoring, resources (explorer), Helm releases, provisioning (only for
 * clusters ZenitDeck set up), access (kubeconfig download and the caller's
 * tokens of this cluster) and RBAC. Tabs load on their first visit. The route
 * `/kubernetes/:id/explorer/:group/:version/:plural/:namespace/:name` opens
 * the resources tab on that object.
 * Operators confirm and remove node links; admins remove the cluster, which
 * needs the name and a fresh second factor (StepUp).
 */
@Component({
  selector: 'app-k8s-cluster-detail',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    CdkMenuTrigger,
    ClusterProvisioning,
    HelmReleasesTab,
    K8sExplorerTab,
    K8sMonitoringTab,
    K8sNodesTab,
    KubeconfigTokens,
    RbacPanel,
    RouterLink,
    VeleroTab,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyState,
    ZIcon,
    ZMetric,
    ZMetrics,
    ZPageHeader,
    ZPanel,
    ZSkeleton,
    ZTabGroup,
    ZTabPanel,
    ZTable,
    ZTableContainer,
    Z_MENU,
  ],
  templateUrl: './k8s-cluster-detail.html',
})
export class K8sClusterDetail {
  /** Cluster id from the route. */
  readonly id = input.required<string>();
  /** Explorer deep link (route parameters, all empty on `/kubernetes/:id`). */
  readonly group = input('');
  readonly version = input('');
  /** Plural resource name of the explorer deep link, e.g. `pods`. */
  readonly plural = input('');
  readonly namespace = input('');
  readonly name = input('');

  private readonly api = inject(KubernetesApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly router = inject(Router);
  private readonly stepUp = inject(StepUp);
  private readonly session = inject(Session);
  private readonly settings = inject(KUBERNETES_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly T = TEXTE.kubernetes;
  protected readonly Z = TEXTE.kubernetes.zustand;
  protected readonly N = TEXTE.kubernetes.nodes;
  protected readonly canWrite = this.session.canWrite;
  protected readonly isAdmin = this.session.isAdmin;
  protected readonly TAB_NODES = TEXTE.k8sNodes.tab;
  protected readonly TAB_MONITORING = TEXTE.k8sMonitoring.tab;
  protected readonly TAB_RESOURCES = TEXTE.k8sExplorer.tab;
  protected readonly TAB_HELM = TEXTE.helm.tab;
  protected readonly TAB_VELERO = TEXTE.backups.velero.titel;
  protected readonly TAB_PROVISIONING = TEXTE.k8sProvisioning.verwaltung.titel;

  /** Object the explorer opens, from the deep link route. */
  protected readonly explorerFocus = computed<ExplorerFocus | undefined>(() => {
    const resource = this.plural();
    if (!resource) {
      return undefined;
    }
    const group = this.group() === CORE_GROUP_SEGMENT ? '' : this.group();
    const namespace = this.namespace() === NO_NAMESPACE_SEGMENT ? '' : this.namespace();
    return { key: typeKey(group, resource), namespace, name: this.name() };
  });
  protected readonly tab = linkedSignal(() => (this.explorerFocus() ? 'resources' : 'overview'));
  /** Tabs opened at least once; hidden tabs load only after their first visit. */
  protected readonly openedTabs = linkedSignal<string, ReadonlySet<string>>({
    source: this.tab,
    computation: (tab, previous) => new Set([...(previous?.value ?? []), tab]),
  });
  /** Bumped after a new kubeconfig, so the token list reloads. */
  protected readonly tokensKey = signal(0);
  /** Node or server currently being linked/unlinked. */
  protected readonly busyNode = linkedSignal({
    source: this.id,
    computation: () => '',
  });
  private readonly now = signal(new Date());
  private destroyed = false;
  private clusterSeq = 0;
  private actionSeq = 0;

  protected readonly cluster = resource({
    params: () => ({ id: this.id() }),
    loader: async ({ params, abortSignal }) => {
      const seq = ++this.clusterSeq;
      const res = await this.api.getCluster(params.id, abortSignal);
      if (
        this.destroyed ||
        abortSignal.aborted ||
        seq !== this.clusterSeq ||
        this.id() !== params.id
      ) {
        throw abortSignal.reason ?? new DOMException('Aborted', 'AbortError');
      }
      this.now.set(new Date());
      return res;
    },
  });

  protected readonly info = computed(() =>
    this.cluster.hasValue() ? this.cluster.value().cluster : undefined,
  );
  protected readonly title = computed(() => this.info()?.name ?? this.T.titel);
  protected readonly subtitle = computed(() => {
    const c = this.info();
    return c
      ? this.T.detailUntertitel(originLabel(c.origin), distributionLabel(c.distribution), c.version)
      : '';
  });
  protected readonly status = computed(() =>
    clusterStatusView(this.info()?.status ?? K8sClusterStatus.UNSPECIFIED),
  );
  protected readonly mode = computed(() => {
    const c = this.info();
    return c ? modeLabel(c.mode) : '';
  });
  /** Cluster imported in mode readonly: no writes offered in the tabs. */
  protected readonly readonlyMode = computed(() => this.info()?.mode === K8sAgentMode.READONLY);
  /** Provisioning tab only for clusters ZenitDeck set up itself. */
  protected readonly provisioned = computed(() => this.info()?.origin === 'provisioned');
  protected readonly memberships = computed(() =>
    this.cluster.hasValue() ? this.cluster.value().memberships : [],
  );
  protected readonly pending = computed(() => this.info()?.status === K8sClusterStatus.PENDING);
  protected readonly offline = computed(() => this.info()?.status === K8sClusterStatus.OFFLINE);

  protected readonly metrics = computed<MetricView[]>(() => {
    const c = this.info();
    if (!c) {
      return [];
    }
    const created = toDate(c.createdAt);
    return [
      {
        label: this.Z.apiServer,
        value: c.apiServerReachable ? this.Z.apiErreichbar : this.Z.apiNichtErreichbar,
        sub: '',
      },
      {
        label: this.Z.version,
        value: c.version || this.T.unbekannt,
        sub: distributionLabel(c.distribution),
      },
      {
        label: this.Z.nodes,
        value: this.T.nodesBereit(c.readyNodeCount, c.nodeCount),
        sub: '',
      },
      {
        label: this.Z.agent,
        value: c.agentConnected ? this.Z.agentVerbunden : this.Z.agentGetrennt,
        sub: [
          c.agentVersion ? `${this.Z.agentVersion} ${c.agentVersion}` : '',
          c.agentConnected
            ? ''
            : `${this.Z.zuletztGesehen}: ${agentSeenText(c, this.now(), this.locale)}`,
        ]
          .filter((s) => s)
          .join(' · '),
      },
      {
        label: this.Z.modus,
        value: this.mode(),
        sub: created ? `${this.Z.importiertAm} ${formatDateTime(created, this.locale)}` : '',
      },
    ];
  });

  protected readonly nodeRows = computed<NodeRow[]>(() =>
    this.cluster.hasValue() ? toNodeRows(this.cluster.value(), this.locale) : [],
  );
  protected readonly suggestionsError = computed(() =>
    this.cluster.hasValue() ? this.cluster.value().suggestionsError : '',
  );

  protected readonly loadError = computed(() => {
    const err = this.cluster.error();
    return err ? apiError(err) : undefined;
  });

  constructor() {
    const timer =
      this.settings.detailRefreshMs > 0
        ? setInterval(() => {
            if (!this.cluster.isLoading()) {
              this.cluster.reload();
            }
          }, this.settings.detailRefreshMs)
        : undefined;
    inject(DestroyRef).onDestroy(() => {
      this.destroyed = true;
      this.clusterSeq++;
      this.actionSeq++;
      if (timer !== undefined) {
        clearInterval(timer);
      }
    });
  }

  protected reload(): void {
    this.cluster.reload();
  }

  protected async kubeconfig(): Promise<void> {
    const c = this.info();
    if (!c) {
      return;
    }
    const clusterId = this.id();
    const ref = this.dialog.open<boolean, KubeconfigDialogData>(KubeconfigDialog, {
      data: { clusterId: c.id, clusterName: c.name },
    });
    if (
      (await firstValueFrom(ref.closed, { defaultValue: undefined })) &&
      !this.destroyed &&
      this.id() === clusterId
    ) {
      this.tokensKey.update((n) => n + 1);
    }
  }

  protected async link(row: NodeRow): Promise<void> {
    const s = row.suggestion;
    if (!s) {
      return;
    }
    const clusterId = this.id();
    const seq = ++this.actionSeq;
    this.busyNode.set(row.nodeName);
    try {
      await this.api.confirmNodeLink(clusterId, s.serverId, row.nodeName, s.role);
      if (this.destroyed || this.id() !== clusterId || seq !== this.actionSeq) {
        return;
      }
      this.toast.success(this.N.verknuepft(row.nodeName, s.serverName));
      this.cluster.reload();
    } catch (err) {
      if (!this.destroyed && this.id() === clusterId && seq === this.actionSeq) {
        this.toast.error(apiErrorText(err), { title: this.N.verknuepfenFehler });
      }
    } finally {
      if (!this.destroyed && seq === this.actionSeq) {
        this.busyNode.set('');
      }
    }
  }

  protected async unlink(row: NodeRow): Promise<void> {
    const clusterId = this.id();
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: this.N.trennenTitel(row.serverName),
        body: this.N.trennenText,
        confirmLabel: this.N.trennen,
        cancelLabel: this.T.abbrechen,
        danger: true,
      }),
      { defaultValue: false },
    );
    if (!confirmed || this.destroyed || this.id() !== clusterId) {
      return;
    }
    const seq = ++this.actionSeq;
    this.busyNode.set(row.nodeName);
    try {
      await this.api.unlinkNode(clusterId, row.serverId);
      if (this.destroyed || this.id() !== clusterId || seq !== this.actionSeq) {
        return;
      }
      this.toast.success(this.N.getrennt(row.serverName));
      this.cluster.reload();
    } catch (err) {
      if (!this.destroyed && this.id() === clusterId && seq === this.actionSeq) {
        this.toast.error(apiErrorText(err), { title: this.N.trennenFehler });
      }
    } finally {
      if (!this.destroyed && seq === this.actionSeq) {
        this.busyNode.set('');
      }
    }
  }

  /** Removes the cluster after name confirmation and a fresh second factor. */
  protected async remove(): Promise<void> {
    const c = this.info();
    if (!c) {
      return;
    }
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: this.T.loeschenTitel(c.name),
        body: this.T.loeschenText,
        confirmLabel: this.T.loeschenBestaetigen,
        cancelLabel: this.T.abbrechen,
        danger: true,
        requireText: c.name,
      }),
      { defaultValue: false },
    );
    if (!confirmed || this.destroyed || this.id() !== c.id) {
      return;
    }
    let command: string;
    try {
      command = await this.stepUp.run(() => this.api.deleteCluster(c.id, c.name));
    } catch (err) {
      if (!this.destroyed && !(err instanceof StepUpCanceledError)) {
        this.toast.error(apiErrorText(err), { title: this.T.loeschenFehlerTitel });
      }
      return;
    }
    this.toast.success(this.T.geloescht(c.name));
    if (!this.destroyed && this.id() === c.id) {
      void this.router.navigate(['/kubernetes']);
    }
    if (command) {
      this.dialog.open<void, CleanupDialogData>(CleanupDialog, { data: { command } });
    }
  }
}
