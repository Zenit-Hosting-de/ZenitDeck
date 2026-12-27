import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  inject,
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
  ZEmptyAction,
  ZEmptyState,
  ZIcon,
  ZNum,
  ZPageHeader,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZTooltip,
} from 'zenit-ui';
import { K8sClusterStatus } from '../../../gen/zenitdeck/api/v1/kubernetes_pb';
import { Session } from '../../core/auth/session';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { ClusterHealthWidget } from '../k8s-monitoring/cluster-health-widget';
import { apiError } from '../rollouts/api-errors';
import { ImportDialog } from './import-dialog';
import { toClusterRows } from './k8s-view';
import { KubeconfigTokens } from './kubeconfig-tokens';
import { KubernetesApi } from './kubernetes-api';
import { KUBERNETES_SETTINGS } from './kubernetes-settings';
import { TEXTE } from '../../i18n/texte';

/**
 * Page "Kubernetes" (route `/kubernetes`): every Kubernetes cluster with
 * origin, distribution, version, agent mode, status, ready nodes and the last
 * contact of the cluster agent, the clusters needing attention first. Admins
 * import clusters through the wizard or set up new k3s/RKE2 clusters
 * (`/kubernetes/new`); each row shows the overall health from the monitoring.
 * Below, the caller's kubeconfig tokens.
 */
@Component({
  selector: 'app-k8s-cluster-list',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ClusterHealthWidget,
    KubeconfigTokens,
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyAction,
    ZEmptyState,
    ZIcon,
    ZNum,
    ZPageHeader,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZTable,
    ZTableContainer,
    ZTooltip,
  ],
  templateUrl: './k8s-cluster-list.html',
})
export class K8sClusterList {
  private readonly api = inject(KubernetesApi);
  private readonly dialog = inject(ZDialog);
  private readonly settings = inject(KUBERNETES_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly isAdmin = inject(Session).isAdmin;

  protected readonly T = TEXTE.kubernetes;
  protected readonly TP = TEXTE.k8sProvisioning.assistent;
  protected readonly TM = TEXTE.k8sMonitoring;
  protected readonly skeletonRows = [0, 1, 2];
  private readonly now = signal(new Date());

  protected readonly clusters = resource({
    loader: async ({ abortSignal }) => {
      const list = await this.api.listClusters(abortSignal);
      this.now.set(new Date());
      return list;
    },
  });

  protected readonly rows = computed(() =>
    toClusterRows(this.clusters.hasValue() ? this.clusters.value() : [], this.now(), this.locale),
  );

  protected readonly subtitle = computed(() => {
    const list = this.clusters.hasValue() ? this.clusters.value() : [];
    return this.T.untertitel(
      list.length,
      list.filter((c) => c.status === K8sClusterStatus.ONLINE).length,
    );
  });

  protected readonly loadError = computed(() => {
    const err = this.clusters.error();
    return err ? apiError(err) : undefined;
  });

  constructor() {
    if (this.settings.listRefreshMs > 0) {
      const timer = setInterval(() => this.reload(), this.settings.listRefreshMs);
      inject(DestroyRef).onDestroy(() => clearInterval(timer));
    }
  }

  protected reload(): void {
    if (!this.clusters.isLoading()) {
      this.clusters.reload();
    }
  }

  /**
   * Opens the import wizard. It links to the new cluster itself once the
   * agent connected; afterwards the list shows the new (possibly pending) entry.
   */
  async import(): Promise<void> {
    const ref = this.dialog.open<string | undefined>(ImportDialog);
    const id = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (id) {
      this.clusters.reload();
    }
  }
}
