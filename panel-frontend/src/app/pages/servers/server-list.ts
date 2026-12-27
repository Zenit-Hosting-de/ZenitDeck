import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  inject,
  linkedSignal,
  resource,
  signal,
} from '@angular/core';
import { debounce, form, FormField, validate } from '@angular/forms/signals';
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
  ZField,
  ZIcon,
  ZInput,
  ZInputGroup,
  ZNum,
  ZPageHeader,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZSortHeader,
  ZTable,
  ZTableContainer,
  ZTooltip,
  type ZSort,
} from 'zenit-ui';
import { ServerStatus } from '../../../gen/zenitdeck/api/v1/server_pb';
import { errorDetail, errorMessage } from '../../core/api/errors';
import { ServerApi, type Labels } from '../../core/api/server-api';
import { injectLiveFeed } from '../../core/metrics/live-metrics';
import { liveStatusView } from '../../core/metrics/live-status';
import { Session } from '../../core/auth/session';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { TEXTE } from '../../i18n/texte';
import { fieldError } from '../../shared/forms';
import { ClusterFilter, filterByMembers } from '../../features/clusters/cluster-filter';
import { parseLabelFilter, sameLabels } from '../../shared/label-editor/labels';
import { PhUsageMeter } from '../../placeholders/usage-meter/usage-meter';
import { EnrollDialog } from './enroll-dialog';
import { EnrollTokens } from './enroll-tokens';
import { sortServerRows, toServerRows } from './server-rows';

/** Delay before skeleton rows replace an empty table, per zenit-ui guidance. */
const SKELETON_DELAY_MS = 300;

/**
 * Server overview: all registered servers as a table with status, labels,
 * live CPU, RAM, disk, network, load and uptime, OS data and last contact, a
 * label filter and an automatic refresh. The live values come from the
 * `WatchLatest` stream (with reconnect and a polling fallback, see `LiveFeed`).
 * Operators and admins also see the open enrollment tokens below the table.
 */
@Component({
  selector: 'app-server-list',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ClusterFilter,
    EnrollTokens,
    FormField,
    PhUsageMeter,
    RouterLink,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyAction,
    ZEmptyState,
    ZField,
    ZIcon,
    ZInput,
    ZInputGroup,
    ZNum,
    ZPageHeader,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZSortHeader,
    ZTable,
    ZTableContainer,
    ZTooltip,
  ],
  templateUrl: './server-list.html',
})
export class ServerList {
  private readonly api = inject(ServerApi);
  private readonly dialog = inject(ZDialog);
  private readonly settings = inject(APP_SETTINGS);
  private readonly session = inject(Session);

  protected readonly T = TEXTE.server;
  protected readonly fieldError = fieldError;
  protected readonly canWrite = this.session.canWrite;
  protected readonly TL = TEXTE.live;
  protected readonly skeletonRows = [0, 1, 2];
  /** Cells shown as "–" while a server has not sent metrics yet. */
  protected readonly metricColumns = ['cpu', 'ram', 'disk', 'net', 'load', 'uptime'] as const;
  protected readonly refreshSeconds = Math.round(this.settings.serverListRefreshMs / 1000);
  protected readonly warnAt = this.settings.metrics.warnPercent;
  protected readonly dangerAt = this.settings.metrics.dangerPercent;

  /** Live metric values of all servers; filtering happens on the rows. */
  private readonly feed = injectLiveFeed();
  protected readonly live = computed(() =>
    liveStatusView(this.feed.mode(), this.feed.error(), this.settings.metrics.pollIntervalMs),
  );

  /** Reference time of the relative "last seen" texts, advanced with every refresh. */
  protected readonly now = signal(new Date());
  protected readonly sort = signal<ZSort | null>({ key: 'name', direction: 'asc' });

  protected readonly filterModel = signal({ filter: '' });
  protected readonly filterForm = form(this.filterModel, (p) => {
    debounce(p.filter, 300);
    validate(p.filter, ({ value }) => {
      const result = parseLabelFilter(value());
      return result.ok
        ? undefined
        : { kind: 'labelFilter', message: TEXTE.server.filterUngueltig(result.invalidEntry) };
    });
  });

  /** The selector sent to the panel; an invalid filter keeps the last valid one. */
  protected readonly selector = linkedSignal<ReturnType<typeof parseLabelFilter>, Labels>({
    source: () => parseLabelFilter(this.filterModel().filter),
    computation: (result, previous) => (result.ok ? result.labels : (previous?.value ?? {})),
    equal: sameLabels,
  });

  /** Chosen logical cluster; empty shows the servers of all clusters. */
  protected readonly cluster = signal('');
  /** Server ids of the chosen cluster, `null` while no cluster is chosen. */
  protected readonly clusterMembers = signal<ReadonlySet<string> | null>(null);

  protected readonly filterActive = computed(
    () => Object.keys(this.selector()).length > 0 || this.cluster() !== '',
  );

  protected readonly servers = resource({
    params: () => ({ labels: this.selector() }),
    loader: ({ params, abortSignal }) => this.api.listServers(params.labels, abortSignal),
  });

  private readonly skeletonDelay = resource({
    params: () => (this.servers.status() === 'loading' ? true : undefined),
    loader: ({ abortSignal }) =>
      new Promise<boolean>((resolve) => {
        const timer = setTimeout(() => resolve(true), SKELETON_DELAY_MS);
        abortSignal.addEventListener('abort', () => clearTimeout(timer));
      }),
  });

  protected readonly showSkeleton = computed(
    () => this.servers.status() === 'loading' && this.skeletonDelay.value() === true,
  );

  protected readonly rows = computed(() => {
    if (!this.servers.hasValue()) {
      return [];
    }
    const rows = toServerRows(filterByMembers(this.servers.value(), this.clusterMembers()), {
      now: this.now(),
      locale: this.settings.locale,
      samples: this.feed.samples(),
      staleAfterMs: this.settings.metrics.staleAfterMs,
      agentHealth: this.settings.agentHealth,
    });
    return sortServerRows(rows, this.sort());
  });

  protected readonly subtitle = computed(() => {
    if (!this.servers.hasValue()) {
      return '';
    }
    const list = this.servers.value();
    const online = list.filter((s) => s.status === ServerStatus.ONLINE).length;
    return TEXTE.server.untertitel(list.length, online);
  });

  protected readonly loadError = computed(() => {
    const err = this.servers.error();
    return err ? { message: errorMessage(err), detail: errorDetail(err) } : undefined;
  });

  constructor() {
    this.feed.start([]);
    // Plain timer handle: nothing reads it, so it stays outside the signal graph.
    const timer = setInterval(() => this.refresh(), this.settings.serverListRefreshMs);
    inject(DestroyRef).onDestroy(() => clearInterval(timer));
  }

  /** Reloads the list unless a load is already running. */
  protected refresh(): void {
    this.now.set(new Date());
    if (!this.servers.isLoading()) {
      this.servers.reload();
    }
  }

  protected resetFilter(): void {
    this.filterForm().reset({ filter: '' });
    this.filterModel.set({ filter: '' });
    this.cluster.set('');
  }

  /** Opens the "add server" dialog and refreshes the list once it closes. */
  protected async addServer(): Promise<void> {
    const ref = this.dialog.open(EnrollDialog);
    await firstValueFrom(ref.closed, { defaultValue: undefined });
    this.refresh();
  }

  protected meterLabel(metric: string, server: string): string {
    return TEXTE.server.meterLabel(metric, server);
  }

  protected hiddenLabelsText(labels: readonly string[]): string {
    return TEXTE.server.weitereLabelsTooltip(labels.join(', '));
  }
}
