import { CdkMenuTrigger } from '@angular/cdk/menu';
import {
  Component,
  DestroyRef,
  computed,
  effect,
  inject,
  input,
  linkedSignal,
  resource,
  signal,
  untracked,
} from '@angular/core';
import { FormField, form, submit } from '@angular/forms/signals';
import { Router, RouterLink } from '@angular/router';
import { Code } from '@connectrpc/connect';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialog,
  ZField,
  ZIcon,
  ZMetric,
  ZMetrics,
  ZPageHeader,
  ZPanel,
  ZSelect,
  ZSkeleton,
  ZSpecList,
  ZTable,
  ZTableContainer,
  ZToast,
  Z_MENU,
} from 'zenit-ui';
import { errorCode, errorDetail, errorMessage } from '../../core/api/errors';
import { MetricsApi } from '../../core/api/metrics-api';
import type { Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import { ServerApi } from '../../core/api/server-api';
import { Session } from '../../core/auth/session';
import { formatBytes, formatMilliseconds, formatPercent } from '../../core/format';
import { injectLiveFeed } from '../../core/metrics/live-metrics';
import { liveStatusView } from '../../core/metrics/live-status';
import { toSampleView } from '../../core/metrics/sample-view';
import { statusView } from '../../core/server-status';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { TEXTE } from '../../i18n/texte';
import { MaintenanceToggle } from '../../features/clusters/maintenance-toggle';
import { PhTimeseriesChart } from '../../placeholders/timeseries-chart/timeseries-chart';
import { PhUsageMeter } from '../../placeholders/usage-meter/usage-meter';
import { LabelEditor } from '../../shared/label-editor/label-editor';
import { ServerNav } from '../../shared/server-nav/server-nav';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { labelRowsSchema } from '../../shared/label-editor/label-schema';
import {
  formatLabel,
  labelsToRows,
  rowsToLabels,
  sameLabels,
  type LabelRow,
} from '../../shared/label-editor/labels';
import { certView, clockView, healthAlerts } from './agent-health';
import { HISTORY_FIELDS, buildHistoryCharts } from './history-charts';
import {
  agentItems,
  capabilityItems,
  inventoryItems,
  lastSeenText,
  liveItems,
  withFreshState,
} from './server-detail-view';

/**
 * Detail page of one server: live metric values and filesystems, history
 * charts over a selectable range, agent facts, inventory, network interfaces,
 * capabilities, the label editor, a ping with round trip time (operators and
 * admins) and deletion (admins) behind a confirmation that requires typing the
 * server name. When the panel asks for a fresh second factor, the shared
 * step-up dialog verifies the TOTP code and the deletion is repeated once.
 */
@Component({
  selector: 'app-server-detail',
  imports: [
    CdkMenuTrigger,
    FormField,
    LabelEditor,
    MaintenanceToggle,
    PhTimeseriesChart,
    PhUsageMeter,
    RouterLink,
    ServerNav,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZField,
    ZIcon,
    ZMetric,
    ZMetrics,
    ZPageHeader,
    ZPanel,
    ZSelect,
    ZSkeleton,
    ZSpecList,
    ZTable,
    ZTableContainer,
    Z_MENU,
  ],
  templateUrl: './server-detail.html',
  styleUrl: './server-detail.scss',
})
export class ServerDetail {
  private readonly api = inject(ServerApi);
  private readonly metricsApi = inject(MetricsApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly router = inject(Router);
  private readonly settings = inject(APP_SETTINGS);
  private readonly session = inject(Session);
  private readonly stepUp = inject(StepUp);

  /** Server id from the route. */
  readonly id = input.required<string>();

  protected readonly T = TEXTE.detail;
  protected readonly TZ = TEXTE.agentZustand;
  protected readonly TEXT_RELOAD = TEXTE.server.erneutLaden;
  protected readonly TL = TEXTE.live;
  /** Labels may be edited from the operator role on (UpdateServerLabels). */
  protected readonly canWrite = this.session.canWrite;
  /** Ping needs the operator role (PingServer). */
  protected readonly canOperate = this.session.canOperate;
  /** Deleting needs the admin role (DeleteServer). */
  protected readonly isAdmin = this.session.isAdmin;

  protected readonly metricSettings = this.settings.metrics;

  /** Live values of this server. */
  private readonly feed = injectLiveFeed();
  protected readonly live = computed(() =>
    liveStatusView(this.feed.mode(), this.feed.error(), this.metricSettings.pollIntervalMs),
  );
  /** Latest sample of this server. */
  private readonly sample = computed(() => this.feed.samples().get(this.id()));
  protected readonly current = computed(() => {
    const sample = this.sample();
    if (!sample) {
      return undefined;
    }
    const view = toSampleView(sample, new Date(), this.metricSettings.staleAfterMs);
    const locale = this.settings.locale;
    return {
      items: liveItems(view, locale),
      stale: view.stale,
      disks: view.disks.map((d) => ({
        ...d,
        percentText: formatPercent(d.percent, locale),
        sizeText: TEXTE.server.belegt(formatBytes(d.usedBytes, locale), formatBytes(d.totalBytes, locale)),
      })),
    };
  });

  /** Range options of the history, from the settings. */
  protected readonly rangeOptions = this.metricSettings.historyRangesSeconds.map((seconds) => ({
    value: String(seconds),
    label: TEXTE.detail.zeitraumOption(seconds),
  }));
  protected readonly historyRefreshSeconds = Math.round(this.metricSettings.historyRefreshMs / 1000);
  /** Form model of the range select; a string because it binds to a native select. */
  protected readonly rangeModel = signal({ range: String(this.metricSettings.historyDefaultRangeSeconds) });
  protected readonly rangeForm = form(this.rangeModel);

  protected readonly history = resource({
    params: () => ({ id: this.id(), seconds: Number(this.rangeModel().range) }),
    loader: async ({ params, abortSignal }) => {
      const to = new Date();
      const from = new Date(to.getTime() - params.seconds * 1000);
      const series = await this.metricsApi.queryRange(
        { serverId: params.id, from, to, fields: HISTORY_FIELDS, includeDisks: true },
        abortSignal,
      );
      return { range: { from, to }, charts: buildHistoryCharts(series) };
    },
  });

  protected readonly historyError = computed(() => {
    const err = this.history.error();
    return err ? errorMessage(err) : '';
  });

  protected readonly server = resource({
    params: () => ({ id: this.id() }),
    loader: ({ params, abortSignal }) => this.api.getServer(params.id, abortSignal),
  });

  /**
   * Result of the periodic refresh of the server (status, last seen, agent
   * facts). Kept apart from `server`, which also feeds the label editor.
   */
  private readonly refreshed = signal<Server | undefined>(undefined);

  private refreshing = false;
  protected readonly pinging = signal(false);
  protected readonly lastPing = signal('');
  protected readonly deleting = signal(false);
  protected readonly savingLabels = signal(false);

  /** Editable copy of the labels; follows the server whenever it is (re)loaded or saved. */
  protected readonly labelRows = linkedSignal<LabelRow[]>(() =>
    this.server.hasValue() ? labelsToRows(this.server.value().labels) : [],
  );
  protected readonly labelForm = form(this.labelRows, labelRowsSchema(this.settings));

  protected readonly labelsChanged = computed(
    () =>
      this.server.hasValue() &&
      !sameLabels(rowsToLabels(this.labelRows()), this.server.value().labels),
  );

  protected readonly view = computed(() => {
    if (!this.server.hasValue()) {
      return undefined;
    }
    const server = withFreshState(this.server.value(), this.refreshed());
    const locale = this.settings.locale;
    const now = new Date();
    const status = statusView(server.status);
    const cert = certView(server, now, locale, this.settings.agentHealth);
    const clock = clockView(server, locale, this.settings.agentHealth);
    return {
      server,
      status,
      subtitle: TEXTE.detail.untertitel(status.text, lastSeenText(server, now, locale)),
      alerts: healthAlerts(cert, clock),
      agent: [...agentItems(server, now, locale, this.lastPing()), ...clock.items],
      certificate: cert,
      inventory: server.inventory ? inventoryItems(server.inventory, locale) : undefined,
      interfaces: server.inventory?.interfaces ?? [],
      capabilities: server.capabilities ? capabilityItems(server.capabilities) : undefined,
      labels: labelsToRows(server.labels).map((row) => formatLabel(row.key, row.value)),
    };
  });

  protected readonly loadError = computed(() => {
    const err = this.server.error();
    if (!err) {
      return undefined;
    }
    const notFound = errorCode(err) === Code.NotFound;
    return {
      notFound,
      title: notFound ? TEXTE.detail.nichtGefundenTitel : TEXTE.detail.ladeFehlerTitel,
      message: notFound ? TEXTE.detail.nichtGefundenText : errorMessage(err),
      detail: notFound ? '' : errorDetail(err),
    };
  });

  constructor() {
    // Restart the feed when the route switches to another server.
    effect(() => {
      const id = this.id();
      untracked(() => this.feed.start([id]));
    });
    const timer = setInterval(() => {
      if (!this.history.isLoading()) {
        this.history.reload();
      }
    }, this.metricSettings.historyRefreshMs);
    // The online/offline state changes while the page is open.
    const stateTimer = setInterval(() => void this.refreshState(), this.settings.serverListRefreshMs);
    inject(DestroyRef).onDestroy(() => {
      clearInterval(timer);
      clearInterval(stateTimer);
    });
  }

  /** Reloads the connection state of the server; failures keep the last state. */
  private async refreshState(): Promise<void> {
    if (!this.server.hasValue() || this.refreshing) {
      return;
    }
    const id = this.id();
    this.refreshing = true;
    try {
      const fresh = await this.api.getServer(id);
      if (fresh.id === this.id()) {
        this.refreshed.set(fresh);
      }
    } catch {
      // The next refresh tries again; load errors are shown by the initial load.
    } finally {
      this.refreshing = false;
    }
  }

  protected meterLabel(mountpoint: string): string {
    return TEXTE.server.meterLabel(mountpoint, this.view()?.server.name ?? '');
  }

  /** Sends a ping and reports the round trip. */
  protected async ping(): Promise<void> {
    this.pinging.set(true);
    try {
      const rtt = formatMilliseconds(await this.api.ping(this.id()), this.settings.locale);
      this.lastPing.set(rtt);
      this.toast.success(TEXTE.detail.pingErgebnis(rtt));
    } catch (err) {
      this.toast.error(errorMessage(err), { title: TEXTE.detail.pingFehler });
    } finally {
      this.pinging.set(false);
    }
  }

  /** Saves the edited labels. */
  protected saveLabels(event: Event): void {
    event.preventDefault();
    void submit(this.labelForm, async () => {
      this.savingLabels.set(true);
      try {
        const updated = await this.api.updateLabels(this.id(), rowsToLabels(this.labelRows()));
        this.server.set(updated);
        this.toast.success(TEXTE.detail.labelsGespeichert);
      } catch (err) {
        this.toast.error(errorMessage(err));
      } finally {
        this.savingLabels.set(false);
      }
    });
  }

  /** Throws away unsaved label changes. */
  protected discardLabels(): void {
    if (this.server.hasValue()) {
      this.labelForm().reset(labelsToRows(this.server.value().labels));
    }
  }

  /**
   * Asks for the server name and deletes the server. A stale second factor
   * opens the step-up dialog; after verification the deletion is repeated
   * once without asking for the name again, cancelling keeps the server.
   */
  protected async delete(): Promise<void> {
    const view = this.view();
    if (!view) {
      return;
    }
    const name = view.server.name;
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: TEXTE.detail.loeschenTitel(name),
        body: TEXTE.detail.loeschenText,
        confirmLabel: TEXTE.detail.loeschenBestaetigen,
        cancelLabel: TEXTE.detail.abbrechen,
        danger: true,
        requireText: name,
        requireLabel: TEXTE.detail.loeschenFeld,
      }),
    );
    if (!confirmed) {
      return;
    }
    this.deleting.set(true);
    try {
      const id = view.server.id;
      await this.stepUp.run(() => this.api.deleteServer(id, name));
      this.toast.success(TEXTE.detail.geloescht(name));
      await this.router.navigateByUrl('/servers');
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.toast.error(errorMessage(err));
      }
    } finally {
      this.deleting.set(false);
    }
  }
}
