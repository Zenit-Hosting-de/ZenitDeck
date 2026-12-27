import { CdkMenuTrigger } from '@angular/cdk/menu';
import {
  ChangeDetectionStrategy,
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
import { Code, createClient } from '@connectrpc/connect';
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
  ZPanelActions,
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
import { ServerService, type Server } from '../../../gen/zenitdeck/api/v1/server_pb';
import { ServerApi } from '../../core/api/server-api';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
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
  changeDetection: ChangeDetectionStrategy.OnPush,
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
    ZPanelActions,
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
  private readonly serverClient = createClient(ServerService, inject(CONNECT_TRANSPORT));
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
  /** Reference time for staleness and relative timestamps, updated on the refresh timer. */
  private readonly now = signal(new Date());
  /** Latest sample of this server. */
  private readonly sample = computed(() => this.feed.samples().get(this.id()));
  protected readonly current = computed(() => {
    const sample = this.sample();
    if (!sample) {
      return undefined;
    }
    const view = toSampleView(sample, this.now(), this.metricSettings.staleAfterMs);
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
   * facts). Kept apart from `server`, which also feeds the label editor, and
   * cleared when the route switches to another server.
   */
  private readonly refreshed = linkedSignal<string, Server | undefined>({
    source: this.id,
    computation: () => undefined,
  });

  private refreshingGen: number | undefined;
  private idGen = 0;
  private destroyed = false;
  protected readonly pinging = linkedSignal<string, boolean>({
    source: this.id,
    computation: () => false,
  });
  protected readonly lastPing = linkedSignal<string, string>({
    source: this.id,
    computation: () => '',
  });
  protected readonly deleting = linkedSignal<string, boolean>({
    source: this.id,
    computation: () => false,
  });
  protected readonly savingLabels = linkedSignal<string, boolean>({
    source: this.id,
    computation: () => false,
  });
  protected readonly revokingCerts = linkedSignal<string, boolean>({
    source: this.id,
    computation: () => false,
  });
  /** Number of certificates revoked by the last successful revocation on this server. */
  protected readonly certRevoked = linkedSignal<string, number | undefined>({
    source: this.id,
    computation: () => undefined,
  });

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
    const now = this.now();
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
      untracked(() => {
        this.idGen++;
        this.refreshingGen = undefined;
        this.now.set(new Date());
        this.feed.start([id]);
      });
    });
    const timer = setInterval(() => {
      if (!this.history.isLoading()) {
        this.history.reload();
      }
    }, this.metricSettings.historyRefreshMs);
    // The online/offline state and metric staleness change while the page is open.
    const stateTimer = setInterval(() => {
      this.now.set(new Date());
      void this.refreshState();
    }, this.settings.serverListRefreshMs);
    inject(DestroyRef).onDestroy(() => {
      this.destroyed = true;
      this.idGen++;
      clearInterval(timer);
      clearInterval(stateTimer);
    });
  }

  /** Reloads the connection state of the server; failures keep the last state. */
  private async refreshState(): Promise<void> {
    if (!this.server.hasValue() || this.refreshingGen === this.idGen || this.destroyed) {
      return;
    }
    const id = this.id();
    const gen = this.idGen;
    this.refreshingGen = gen;
    try {
      const fresh = await this.api.getServer(id);
      if (!this.destroyed && gen === this.idGen && fresh.id === this.id()) {
        this.refreshed.set(fresh);
      }
    } catch {
      // The next refresh tries again; load errors are shown by the initial load.
    } finally {
      if (this.refreshingGen === gen) {
        this.refreshingGen = undefined;
      }
    }
  }

  protected meterLabel(mountpoint: string): string {
    return TEXTE.server.meterLabel(mountpoint, this.view()?.server.name ?? '');
  }

  /** Sends a ping and reports the round trip. */
  protected async ping(): Promise<void> {
    const id = this.id();
    const gen = this.idGen;
    this.pinging.set(true);
    try {
      const rtt = formatMilliseconds(await this.api.ping(id), this.settings.locale);
      if (this.destroyed || gen !== this.idGen || id !== this.id()) {
        return;
      }
      this.lastPing.set(rtt);
      this.toast.success(TEXTE.detail.pingErgebnis(rtt));
    } catch (err) {
      if (!this.destroyed && gen === this.idGen && id === this.id()) {
        this.toast.error(errorMessage(err), { title: TEXTE.detail.pingFehler });
      }
    } finally {
      if (!this.destroyed && gen === this.idGen) {
        this.pinging.set(false);
      }
    }
  }

  /** Saves the edited labels. */
  protected saveLabels(event: Event): void {
    event.preventDefault();
    void submit(this.labelForm, async () => {
      const id = this.id();
      const gen = this.idGen;
      this.savingLabels.set(true);
      try {
        const updated = await this.api.updateLabels(id, rowsToLabels(this.labelRows()));
        if (this.destroyed || gen !== this.idGen || id !== this.id()) {
          return;
        }
        this.server.set(updated);
        this.toast.success(TEXTE.detail.labelsGespeichert);
      } catch (err) {
        if (!this.destroyed && gen === this.idGen && id === this.id()) {
          this.toast.error(errorMessage(err));
        }
      } finally {
        if (!this.destroyed && gen === this.idGen) {
          this.savingLabels.set(false);
        }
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
   * Revokes all agent certificates of this server after typing the server name.
   * Requires admin and a fresh second factor (StepUp).
   */
  protected async revokeCertificates(): Promise<void> {
    const view = this.view();
    if (!view || !this.isAdmin()) {
      return;
    }
    const id = view.server.id;
    const name = view.server.name;
    const gen = this.idGen;
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: TEXTE.agentZustand.widerrufenTitel(name),
        body: TEXTE.agentZustand.widerrufenText,
        confirmLabel: TEXTE.agentZustand.widerrufenBestaetigen,
        cancelLabel: TEXTE.detail.abbrechen,
        danger: true,
        requireText: name,
        requireLabel: TEXTE.agentZustand.widerrufenFeld,
      }),
      { defaultValue: false },
    );
    if (!confirmed || this.destroyed || gen !== this.idGen || id !== this.id()) {
      return;
    }
    this.revokingCerts.set(true);
    try {
      const res = await this.stepUp.run(() =>
        this.serverClient.revokeAgentCertificates({ id, confirmName: name }),
      );
      if (this.destroyed || gen !== this.idGen || id !== this.id()) {
        return;
      }
      this.certRevoked.set(res.revoked);
      this.refreshed.set(undefined);
      this.server.reload();
      this.toast.success(TEXTE.agentZustand.widerrufenErfolg(res.revoked));
    } catch (err) {
      if (
        !(err instanceof StepUpCanceledError) &&
        !this.destroyed &&
        gen === this.idGen &&
        id === this.id()
      ) {
        this.toast.error(errorMessage(err), { title: TEXTE.agentZustand.widerrufenFehler });
      }
    } finally {
      if (!this.destroyed && gen === this.idGen) {
        this.revokingCerts.set(false);
      }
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
    const id = view.server.id;
    const name = view.server.name;
    const gen = this.idGen;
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
    if (!confirmed || this.destroyed || gen !== this.idGen || id !== this.id()) {
      return;
    }
    this.deleting.set(true);
    try {
      await this.stepUp.run(() => this.api.deleteServer(id, name));
      this.toast.success(TEXTE.detail.geloescht(name));
      if (!this.destroyed && gen === this.idGen) {
        await this.router.navigateByUrl('/servers');
      }
    } catch (err) {
      if (!(err instanceof StepUpCanceledError) && !this.destroyed && gen === this.idGen) {
        this.toast.error(errorMessage(err));
      }
    } finally {
      if (!this.destroyed && gen === this.idGen) {
        this.deleting.set(false);
      }
    }
  }
}
