import { CdkMenuTrigger } from '@angular/cdk/menu';
import { ChangeDetectionStrategy, Component, DestroyRef, computed, inject, input, linkedSignal, resource, signal } from '@angular/core';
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
  ZMetric,
  ZMetrics,
  ZNum,
  ZPageHeader,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZTabGroup,
  ZTabPanel,
  ZTable,
  ZTableContainer,
  ZToast,
  ZTooltip,
  Z_MENU,
} from 'zenit-ui';
import type {
  ClusterMember,
  ConfigItem,
  LogicalCluster,
  MetricAggregate,
  Rollout,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { Session } from '../../core/auth/session';
import { formatDateTime, formatNumber, formatPercent, formatRelative, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { CLUSTER_PLUGINS_SETTINGS, ClusterPluginStatus, isPluginClusterType } from '../cluster-plugins';
import { apiError, apiErrorText } from '../rollouts/api-errors';
import { RolloutList } from '../rollouts/rollout-list';
import { rolloutName } from '../rollouts/rollout-view';
import {
  StartRolloutDialog,
  type StartRolloutDialogData,
} from '../rollouts/start-rollout-dialog';
import { AddMembersDialog, type AddMembersDialogData } from './add-members-dialog';
import { ClusterDialog, type ClusterDialogData } from './cluster-dialog';
import { healthView, toMemberRows, typeLabel, type MemberRow } from './cluster-rows';
import { ClustersApi } from './clusters-api';
import { CLUSTERS_SETTINGS } from './clusters-settings';
import { ConfigItemDialog, type ConfigItemDialogData } from './config-item-dialog';
import { kindLabel, specSummary } from './config-kinds';
import { DriftPanel } from './drift-panel';
import { RolesDialog, type RolesDialogData } from './roles-dialog';
import { TEXTE } from '../../i18n/texte';

/** A metric card of the health panel. */
interface MetricView {
  readonly label: string;
  readonly value: string;
  readonly unit: string;
  readonly percent: number | null;
  readonly sub: string;
}

/**
 * Detail page of a logical cluster (route `/clusters/:id`, `id` arrives
 * through `withComponentInputBinding`): health with aggregated metrics, then
 * tabs for members (roles, add, remove), the shared configuration items per
 * kind, the drift report with "Drift prüfen" and "Angleichen", and the
 * rollouts of the cluster with "Rollout starten" (plan preview, then start).
 * Writes need the operator role, deleting the
 * cluster the admin role.
 */
@Component({
  selector: 'app-cluster-detail',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    CdkMenuTrigger,
    ClusterPluginStatus,
    DriftPanel,
    RolloutList,
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyAction,
    ZEmptyState,
    ZIcon,
    ZMetric,
    ZMetrics,
    ZNum,
    ZPageHeader,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZTabGroup,
    ZTabPanel,
    ZTable,
    ZTableContainer,
    ZTooltip,
    Z_MENU,
  ],
  templateUrl: './cluster-detail.html',
})
export class ClusterDetail {
  /** Cluster id from the route. */
  readonly id = input.required<string>();

  private readonly api = inject(ClustersApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly router = inject(Router);
  private readonly stepUp = inject(StepUp);
  private readonly session = inject(Session);
  private readonly settings = inject(CLUSTERS_SETTINGS);
  private readonly pluginTypes = inject(CLUSTER_PLUGINS_SETTINGS).pluginTypes;
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly T = TEXTE.cluster;
  protected readonly M = TEXTE.cluster.mitglieder;
  protected readonly K = TEXTE.cluster.konfiguration;
  protected readonly canWrite = this.session.canWrite;
  protected readonly isAdmin = this.session.isAdmin;
  protected readonly startRolloutLabel = TEXTE.rollouts.start.button;
  protected readonly pluginTab = TEXTE.clusterPlugins.tab;
  /** True for cluster types with a plugin status view (Proxmox, Ceph, HA). */
  protected readonly isPluginType = (type: string) => isPluginClusterType(type, this.pluginTypes);
  protected readonly tab = linkedSignal<string, string>({
    source: this.id,
    computation: () => 'members',
  });
  /**
   * Tabs opened at least once. zenit-ui creates the components of hidden tab
   * panels, so the drift report, the rollout list and the plugin status are only mounted (and
   * load) once their tab was opened; afterwards they stay, so a running drift
   * check keeps its progress across tab changes.
   */
  protected readonly openedTabs = linkedSignal<{ id: string; tab: string }, ReadonlySet<string>>({
    source: () => ({ id: this.id(), tab: this.tab() }),
    computation: ({ id, tab }, previous) =>
      previous?.source.id === id ? new Set([...previous.value, tab]) : new Set([tab]),
  });
  protected readonly kind = kindLabel;
  private readonly now = signal(new Date());

  protected readonly cluster = resource({
    params: () => ({ id: this.id() }),
    loader: ({ params, abortSignal }) => this.api.getCluster(params.id, abortSignal),
  });
  protected readonly health = resource({
    params: () => ({ id: this.id() }),
    loader: ({ params, abortSignal }) => this.api.getClusterHealth(params.id, abortSignal),
  });
  protected readonly config = resource({
    params: () => ({ id: this.id() }),
    loader: ({ params, abortSignal }) => this.api.listConfigItems(params.id, abortSignal),
  });

  protected readonly info = computed<LogicalCluster | undefined>(() =>
    this.cluster.hasValue() ? this.cluster.value().cluster : undefined,
  );
  private readonly members = computed<readonly ClusterMember[]>(() =>
    this.cluster.hasValue() ? this.cluster.value().members : [],
  );
  protected readonly items = computed<readonly ConfigItem[]>(() =>
    this.config.hasValue() ? this.config.value().items : [],
  );
  protected readonly itemRows = computed(() =>
    [...this.items()]
      .sort((a, b) => a.kind.localeCompare(b.kind) || a.name.localeCompare(b.name))
      .map((item) => ({
        item,
        kind: kindLabel(item.kind),
        roles:
          item.roles.length === 0 ? this.K.alleMitglieder : this.K.nurRollen(item.roles.join(', ')),
        summary: specSummary(item.kind, item.specJson),
        version: this.K.stand(item.version, item.updatedBy || '–'),
      })),
  );

  protected readonly memberRows = computed<MemberRow[]>(() =>
    toMemberRows(
      this.members(),
      this.health.hasValue() ? this.health.value().members : [],
      this.now(),
      this.locale,
    ),
  );

  protected readonly title = computed(() => this.info()?.name ?? '');
  protected readonly subtitle = computed(() => {
    const c = this.info();
    return c ? c.description || typeLabel(c.type) : '';
  });
  protected readonly state = computed(() =>
    healthView(this.health.hasValue() ? this.health.value().state : undefined),
  );
  protected readonly reasons = computed(() =>
    this.health.hasValue() ? this.health.value().reasons : [],
  );

  protected readonly metrics = computed<MetricView[]>(() => {
    if (!this.health.hasValue()) {
      return [];
    }
    const h = this.health.value();
    const X = TEXTE.cluster.metriken;
    const aggregate = (label: string, a: MetricAggregate | undefined): MetricView =>
      a && a.samples > 0
        ? {
            label,
            value: formatNumber(Math.round(a.avg * 10) / 10, this.locale),
            unit: '%',
            percent: a.avg,
            sub: X.maxWert(formatPercent(a.max, this.locale), a.samples),
          }
        : { label, value: '–', unit: '', percent: null, sub: X.keineDaten };
    const memberSub = [
      h.membersOffline > 0 ? X.offline(h.membersOffline) : '',
      h.membersInMaintenance > 0 ? X.inWartung(h.membersInMaintenance) : '',
    ]
      .filter((s) => s)
      .join(' · ');
    const checked = toDate(h.driftCheckedAt);
    return [
      {
        label: X.mitglieder,
        value: `${h.membersOnline}`,
        unit: `/ ${h.membersTotal}`,
        percent: null,
        sub: memberSub,
      },
      aggregate(X.cpu, h.cpu),
      aggregate(X.speicher, h.memory),
      aggregate(X.disk, h.disk),
      { label: X.alarme, value: `${h.alertsFiring}`, unit: '', percent: null, sub: '' },
      {
        label: X.drift,
        value: `${h.driftOutOfSync}`,
        unit: `/ ${h.driftInSync + h.driftOutOfSync + h.driftErrors}`,
        percent: null,
        sub: checked
          ? `${X.driftText(h.driftOutOfSync, h.driftErrors)} · ${X.driftStand(formatRelative(checked, this.now(), this.locale))}`
          : X.driftNie,
      },
    ];
  });

  protected readonly loadError = computed(() => {
    const err = this.cluster.error();
    return err ? apiError(err) : undefined;
  });
  protected readonly configError = computed(() => {
    const err = this.config.error();
    return err ? apiError(err) : undefined;
  });

  constructor() {
    if (this.settings.detailRefreshMs > 0) {
      const timer = setInterval(() => this.refreshHealth(), this.settings.detailRefreshMs);
      inject(DestroyRef).onDestroy(() => clearInterval(timer));
    }
  }

  protected maintenanceTitle(row: MemberRow): string {
    return row.maintenanceText || TEXTE.cluster.mitglieder.inWartung;
  }

  protected reloadAll(): void {
    this.now.set(new Date());
    this.cluster.reload();
    this.health.reload();
    this.config.reload();
  }

  protected refreshHealth(): void {
    this.now.set(new Date());
    if (!this.health.isLoading()) {
      this.health.reload();
    }
  }

  protected async edit(): Promise<void> {
    const cluster = this.info();
    if (!cluster) {
      return;
    }
    const clusterId = cluster.id;
    const ref = this.dialog.open<LogicalCluster, ClusterDialogData>(ClusterDialog, {
      data: { cluster, types: [] },
    });
    if ((await firstValueFrom(ref.closed, { defaultValue: undefined })) && clusterId === this.id()) {
      this.toast.success(TEXTE.cluster.dialog.gespeichert);
      this.cluster.reload();
    }
  }

  protected async remove(): Promise<void> {
    const cluster = this.info();
    if (!cluster) {
      return;
    }
    const clusterId = cluster.id;
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: TEXTE.cluster.loeschenTitel(cluster.name),
        body: TEXTE.cluster.loeschenText,
        confirmLabel: TEXTE.cluster.loeschenBestaetigen,
        cancelLabel: TEXTE.cluster.dialog.abbrechen,
        danger: true,
        requireText: cluster.name,
      }),
      { defaultValue: false },
    );
    if (!confirmed || clusterId !== this.id()) {
      return;
    }
    try {
      await this.stepUp.run(() => this.api.deleteCluster(clusterId, cluster.name));
      this.toast.success(TEXTE.cluster.geloescht(cluster.name));
      if (clusterId === this.id()) {
        void this.router.navigate(['/clusters']);
      }
    } catch (err) {
      if (!(err instanceof StepUpCanceledError) && clusterId === this.id()) {
        this.toast.error(apiErrorText(err), { title: TEXTE.cluster.loeschenFehlerTitel });
      }
    }
  }

  protected async addMembers(): Promise<void> {
    const clusterId = this.id();
    const ref = this.dialog.open<number, AddMembersDialogData>(AddMembersDialog, {
      data: { clusterId, memberIds: this.members().map((m) => m.serverId) },
    });
    const added = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (added && clusterId === this.id()) {
      this.toast.success(TEXTE.cluster.hinzufuegenDialog.hinzugefuegt(added));
      this.cluster.reload();
      this.health.reload();
    }
  }

  /** Opens "Rollout starten" for the members of this cluster and opens the started rollout. */
  protected async startRollout(): Promise<void> {
    const cluster = this.info();
    if (!cluster) {
      return;
    }
    const clusterId = cluster.id;
    const members = [...this.members()].sort((a, b) => a.serverName.localeCompare(b.serverName));
    const roles = [...new Set(members.flatMap((m) => m.roles))].sort((a, b) => a.localeCompare(b));
    const ref = this.dialog.open<Rollout, StartRolloutDialogData>(StartRolloutDialog, {
      data: {
        cluster: { id: clusterId, name: cluster.name, roles },
        servers: members.map((m) => ({ id: m.serverId, name: m.serverName || m.serverId })),
        canReboot: this.isAdmin(),
      },
    });
    const rollout = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (rollout && clusterId === this.id()) {
      this.toast.success(TEXTE.rollouts.start.gestartet(rolloutName(rollout)));
      void this.router.navigate(['/rollouts', rollout.id]);
    }
  }

  protected async editRoles(row: MemberRow): Promise<void> {
    const clusterId = this.id();
    const ref = this.dialog.open<unknown, RolesDialogData>(RolesDialog, {
      data: { clusterId, serverId: row.serverId, serverName: row.name, roles: row.roles },
    });
    if ((await firstValueFrom(ref.closed, { defaultValue: undefined })) && clusterId === this.id()) {
      this.toast.success(TEXTE.cluster.rollenDialog.gespeichert);
      this.cluster.reload();
    }
  }

  protected async removeMember(row: MemberRow): Promise<void> {
    const clusterId = this.id();
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: this.M.entfernenTitel(row.name),
        body: this.M.entfernenText,
        confirmLabel: this.M.entfernenBestaetigen,
        cancelLabel: TEXTE.cluster.dialog.abbrechen,
        danger: true,
      }),
      { defaultValue: false },
    );
    if (!confirmed || clusterId !== this.id()) {
      return;
    }
    try {
      await this.api.removeMembers(clusterId, [row.serverId]);
      if (clusterId !== this.id()) {
        return;
      }
      this.toast.success(this.M.entfernt(row.name));
      this.cluster.reload();
      this.health.reload();
    } catch (err) {
      if (clusterId === this.id()) {
        this.toast.error(apiErrorText(err), { title: this.M.fehlerTitel });
      }
    }
  }

  protected async editItem(item?: ConfigItem): Promise<void> {
    const clusterId = this.id();
    const ref = this.dialog.open<ConfigItem, ConfigItemDialogData>(ConfigItemDialog, {
      data: {
        clusterId,
        item,
        kinds: this.config.hasValue() ? this.config.value().kinds : [],
      },
    });
    const saved = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (saved && clusterId === this.id()) {
      this.toast.success(this.K.gespeichert(saved.name));
      this.config.reload();
    }
  }

  protected async deleteItem(item: ConfigItem): Promise<void> {
    const clusterId = this.id();
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: this.K.loeschenTitel(item.name),
        body: this.K.loeschenText,
        confirmLabel: this.K.loeschenBestaetigen,
        cancelLabel: TEXTE.cluster.dialog.abbrechen,
        danger: true,
      }),
      { defaultValue: false },
    );
    if (!confirmed || clusterId !== this.id()) {
      return;
    }
    try {
      await this.api.deleteConfigItem(clusterId, item.id);
      if (clusterId !== this.id()) {
        return;
      }
      this.toast.success(this.K.geloescht(item.name));
      this.config.reload();
    } catch (err) {
      if (clusterId === this.id()) {
        this.toast.error(apiErrorText(err), { title: this.K.fehlerTitel });
      }
    }
  }

  protected dateTime(date: Date): string {
    return formatDateTime(date, this.locale);
  }
}
