import { ChangeDetectionStrategy, Component, DestroyRef, computed, effect, inject, resource, signal, untracked } from '@angular/core';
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
  ZPageHeader,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZToast,
  ZTooltip,
} from 'zenit-ui';
import type { LogicalCluster } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { Session } from '../../core/auth/session';
import { apiError } from '../rollouts/api-errors';
import { ClusterDialog, type ClusterDialogData } from './cluster-dialog';
import {
  mapLimited,
  sortClusterRows,
  toClusterRows,
  type HealthResult,
} from './cluster-rows';
import { ClustersApi } from './clusters-api';
import { CLUSTERS_SETTINGS } from './clusters-settings';
import { TEXTE } from '../../i18n/texte';

/**
 * Page "Cluster" (route `/clusters`): every logical cluster with members
 * online/total, health, firing alerts and servers in maintenance, worst
 * health first. Health comes from GetClusterHealth per cluster, a few at a
 * time. Operators create clusters.
 */
@Component({
  selector: 'app-cluster-list',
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
    ZPageHeader,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZTable,
    ZTableContainer,
    ZTooltip,
  ],
  templateUrl: './cluster-list.html',
})
export class ClusterList {
  private readonly api = inject(ClustersApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly router = inject(Router);
  private readonly settings = inject(CLUSTERS_SETTINGS);
  protected readonly canWrite = inject(Session).canWrite;

  protected readonly T = TEXTE.cluster;
  protected readonly skeletonRows = [0, 1, 2];

  protected readonly clusters = resource({
    loader: ({ abortSignal }) => this.api.listClusters('', abortSignal),
  });

  private readonly health = signal<ReadonlyMap<string, HealthResult>>(new Map());
  private healthRun = 0;

  protected readonly rows = computed(() =>
    sortClusterRows(
      toClusterRows(this.clusters.hasValue() ? this.clusters.value().clusters : [], this.health()),
    ),
  );

  protected readonly subtitle = computed(() => {
    const list = this.clusters.hasValue() ? this.clusters.value().clusters : [];
    return this.T.untertitel(
      list.length,
      list.reduce((sum, c) => sum + c.memberCount, 0),
    );
  });

  protected readonly loadError = computed(() => {
    const err = this.clusters.error();
    return err ? apiError(err) : undefined;
  });

  constructor() {
    effect(() => {
      if (!this.clusters.hasValue()) {
        return;
      }
      const list = this.clusters.value().clusters;
      untracked(() => void this.loadHealth(list));
    });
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

  /** Loads the health of every cluster, `healthConcurrency` at a time; keeps old values meanwhile. */
  private async loadHealth(list: readonly LogicalCluster[]): Promise<void> {
    const run = ++this.healthRun;
    await mapLimited(list, this.settings.healthConcurrency, async (c) => {
      let result: HealthResult;
      try {
        result = { state: 'ok', health: await this.api.getClusterHealth(c.id) };
      } catch {
        result = { state: 'error' };
      }
      if (run === this.healthRun) {
        this.health.update((map) => new Map(map).set(c.id, result));
      }
    });
  }

  async create(): Promise<void> {
    const ref = this.dialog.open<LogicalCluster, ClusterDialogData>(ClusterDialog, {
      data: { types: this.clusters.hasValue() ? this.clusters.value().types : [] },
    });
    const cluster = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (cluster) {
      this.toast.success(this.T.dialog.angelegt(cluster.name));
      void this.router.navigate(['/clusters', cluster.id]);
    }
  }
}
