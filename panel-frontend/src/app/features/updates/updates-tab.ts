import { ChangeDetectionStrategy, Component, DestroyRef, computed, inject, input, resource, signal } from '@angular/core';
import { FormField, debounce, form, maxLength } from '@angular/forms/signals';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZCheckbox,
  ZDialog,
  ZEmptyAction,
  ZEmptyState,
  ZField,
  ZIcon,
  ZInput,
  ZInputGroup,
  ZMetric,
  ZMetrics,
  ZPanel,
  ZPanelActions,
  ZSegment,
  ZSkeleton,
  ZSortHeader,
  ZSpecList,
  ZTable,
  ZTableContainer,
  ZToast,
  ZTooltip,
  type ZSegmentOption,
  type ZSort,
} from 'zenit-ui';
import { JobState } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { ServerApi } from '../../core/api/server-api';
import { formatDateTime, formatNumber } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { onVisibleInterval } from '../../core/visibility';
import { capabilityState, mayRequest } from '../../shared/capabilities/capability-state';
import { fieldError } from '../../shared/forms';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { AgentPanel } from './agent-panel';
import { InstallDialog, type InstallChoice, type InstallDialogData } from './install-dialog';
import { JobProgress } from './job-progress';
import { isCancelable, toJobRows } from './job-view';
import {
  filterUpdateRows,
  lastUpgradeItems,
  pruneSelection,
  refreshedText,
  selectAllState,
  sortUpdateRows,
  toUpdateRows,
  upgradeStatusView,
  type UpdateFilter,
  type UpdateRow,
} from './update-rows';
import { UpdatesApi } from './updates-api';
import { updatesError } from './updates-errors';
import { UPDATES_SETTINGS } from './updates-settings';
import { TEXTE } from '../../i18n/texte';

/**
 * "Updates" tab of the server detail page: the available package updates of
 * one server (security updates highlighted, with severity), counts, the
 * reboot-required state with its reasons and the running kernel, the time of
 * the last refresh, and the actions refresh (operator), install now or
 * scheduled (operator; with a reboot policy admin) and reboot (admin, typed
 * server name, fresh second factor). Started jobs open in the live
 * {@link JobProgress} view; the recent jobs of the server are listed below.
 * The {@link AgentPanel} below shows the agent version and starts an agent
 * self-update; it stays available when the packages capability is off.
 *
 * Inputs: `serverId`, `canWrite` (operator or admin) and `isAdmin`. Hidden
 * actions are a convenience only; the panel enforces roles anyway.
 *
 * The tab loads the server first: if its agent announced capabilities without
 * "packages" (local policy, SECURITY 4.3), it requests neither updates nor
 * jobs and shows a notice instead of the list and the actions. Unknown
 * capabilities (agent never connected, server not loadable) leave the
 * decision to the agent.
 */
@Component({
  selector: 'app-updates-tab',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    AgentPanel,
    FormField,
    JobProgress,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZCheckbox,
    ZEmptyAction,
    ZEmptyState,
    ZField,
    ZIcon,
    ZInput,
    ZInputGroup,
    ZMetric,
    ZMetrics,
    ZPanel,
    ZPanelActions,
    ZSegment,
    ZSkeleton,
    ZSortHeader,
    ZSpecList,
    ZTable,
    ZTableContainer,
    ZTooltip,
  ],
  templateUrl: './updates-tab.html',
})
export class UpdatesTab {
  /** Server whose updates are shown. */
  readonly serverId = input.required<string>();
  /** True if the user may refresh and install (role operator or admin). */
  readonly canWrite = input(false);
  /** True if the user may reboot and install with a reboot (role admin). */
  readonly isAdmin = input(false);

  private readonly api = inject(UpdatesApi);
  private readonly serverApi = inject(ServerApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly stepUp = inject(StepUp);
  private readonly settings = inject(UPDATES_SETTINGS);
  protected readonly locale = inject(APP_SETTINGS).locale;

  protected readonly T = TEXTE.updates;
  protected readonly fieldError = fieldError;
  protected readonly skeletonRows = [0, 1, 2, 3];
  protected readonly refreshSeconds = Math.round(this.settings.tabRefreshMs / 1000);
  protected readonly filterOptions: ZSegmentOption[] = [
    { value: 'all', label: TEXTE.updates.ansicht.alle },
    { value: 'security', label: TEXTE.updates.ansicht.sicherheit },
  ];

  protected readonly filter = signal<string>('all');
  protected readonly sort = signal<ZSort | null>(null);
  protected readonly searchModel = signal({ search: '' });
  protected readonly searchForm = form(this.searchModel, (p) => {
    debounce(p.search, 200);
    maxLength(p.search, this.settings.searchMaxLength, {
      message: TEXTE.updates.sucheZuLang(this.settings.searchMaxLength),
    });
  });

  /** Keys of the selected packages (may hold keys that vanished; see `selection`). */
  private readonly selected = signal<ReadonlySet<string>>(new Set());
  /** Job shown in the progress view. */
  protected readonly activeJob = signal<string | undefined>(undefined);
  protected readonly refreshing = signal(false);
  protected readonly rebooting = signal(false);
  protected readonly installing = signal(false);
  /** Reference time of relative texts, advanced with every reload. */
  private readonly now = signal(new Date());

  /** The server itself, for its name, running kernel and capabilities; failures are tolerated. */
  private readonly server = resource({
    params: () => ({ serverId: this.serverId() }),
    loader: ({ params, abortSignal }) => this.serverApi.getServer(params.serverId, abortSignal),
  });

  /** State of the capability "packages" of the server. */
  protected readonly capability = computed(() => capabilityState(this.server, 'packages'));
  /** The local agent policy switched the capability off: nothing is requested. */
  protected readonly policyDisabled = computed(() => this.capability() === 'disabled');
  /** True while the updates are being loaded or the capabilities are not yet known. */
  protected readonly loading = computed(
    () => !this.state.hasValue() && (this.state.isLoading() || this.capability() === 'pending'),
  );

  protected readonly state = resource({
    params: () => (mayRequest(this.capability()) ? { serverId: this.serverId() } : undefined),
    loader: ({ params, abortSignal }) => this.api.getServerUpdates(params.serverId, abortSignal),
  });

  protected readonly jobs = resource({
    params: () => (mayRequest(this.capability()) ? { serverId: this.serverId() } : undefined),
    loader: ({ params, abortSignal }) =>
      this.api.listJobs(
        { serverId: params.serverId, pageSize: this.settings.jobs.recentJobs },
        abortSignal,
      ),
  });

  protected readonly serverName = computed(() => {
    const state = this.state.hasValue() ? this.state.value() : undefined;
    if (state?.serverName) {
      return state.serverName;
    }
    return this.server.hasValue() ? this.server.value().name : '';
  });

  /** The loaded server, for the agent panel; `undefined` while loading or on failure. */
  protected readonly serverValue = computed(() =>
    this.server.hasValue() ? this.server.value() : undefined,
  );

  protected readonly runningKernel = computed(() =>
    this.server.hasValue() ? (this.server.value().inventory?.kernel ?? '') : '',
  );

  private readonly allRows = computed(() =>
    toUpdateRows(this.state.hasValue() ? (this.state.value()?.updates ?? []) : []),
  );

  protected readonly rows = computed(() => {
    const search = this.searchModel().search;
    const valid = search.length <= this.settings.searchMaxLength;
    return sortUpdateRows(
      filterUpdateRows(this.allRows(), this.filter() as UpdateFilter, valid ? search : ''),
      this.sort(),
    );
  });

  /** Selected keys that still exist. */
  protected readonly selection = computed(() => pruneSelection(this.selected(), this.allRows()));
  protected readonly selectAll = computed(() => selectAllState(this.selection(), this.rows()));

  protected readonly filterActive = computed(
    () => this.filter() !== 'all' || this.searchModel().search.trim() !== '',
  );

  protected readonly view = computed(() => {
    if (!this.state.hasValue()) {
      return undefined;
    }
    const state = this.state.value();
    const fmt = (n: number) => formatNumber(n, this.locale);
    const lastUpgrade = state?.lastUpgrade;
    return {
      state,
      connected: state?.connected ?? false,
      refreshed: !!state?.refreshedAt,
      refreshedText: refreshedText(state, this.now(), this.locale),
      total: state?.totalCount ?? 0,
      security: state?.securityCount ?? 0,
      totalText: fmt(state?.totalCount ?? 0),
      securityText: state?.securityInfoAvailable === false ? '–' : fmt(state?.securityCount ?? 0),
      selectedText: fmt(this.selection().size),
      rebootRequired: state?.rebootRequired ?? false,
      rebootReasons: state?.rebootReasons ?? [],
      refreshError: state?.refreshError ?? '',
      manager: state?.manager ?? '',
      securityInfoAvailable: state?.securityInfoAvailable ?? true,
      lastUpgrade: lastUpgrade
        ? {
            status: upgradeStatusView(lastUpgrade.status),
            items: lastUpgradeItems(lastUpgrade, this.locale),
          }
        : undefined,
    };
  });

  protected readonly countText = computed(() =>
    TEXTE.updates.anzahl(this.rows().length, this.allRows().length),
  );

  protected readonly loadError = computed(() => {
    const err = this.state.error();
    return err ? updatesError(err) : undefined;
  });

  protected readonly jobRows = computed(() =>
    this.jobs.hasValue() ? toJobRows(this.jobs.value().jobs, this.now(), this.locale) : [],
  );
  protected readonly jobsError = computed(() => {
    const err = this.jobs.error();
    return err ? updatesError(err) : undefined;
  });
  private readonly hasActiveJob = computed(
    () => this.jobs.hasValue() && this.jobs.value().jobs.some((j) => isCancelable(j.state)),
  );

  constructor() {
    const destroyRef = inject(DestroyRef);
    const hasTabRefresh =
      Number.isFinite(this.settings.tabRefreshMs) && this.settings.tabRefreshMs > 0;
    onVisibleInterval(this.settings.tabRefreshMs, () => this.reload(), { destroyRef });
    onVisibleInterval(
      this.settings.jobs.activeJobPollMs,
      () => {
        if (this.hasActiveJob() && !this.jobs.isLoading()) {
          this.jobs.reload();
        }
      },
      { destroyRef, refreshOnVisible: !hasTabRefresh },
    );
  }

  /** Reloads state and jobs unless a load is already running. */
  protected reload(): void {
    this.now.set(new Date());
    if (!mayRequest(this.capability())) {
      return;
    }
    if (!this.state.isLoading()) {
      this.state.reload();
    }
    if (!this.jobs.isLoading()) {
      this.jobs.reload();
    }
  }

  protected resetFilter(): void {
    this.filter.set('all');
    this.searchForm().reset({ search: '' });
    this.searchModel.set({ search: '' });
  }

  protected isSelected(row: UpdateRow): boolean {
    return this.selection().has(row.key);
  }

  protected toggle(row: UpdateRow, checked: boolean): void {
    this.selected.update((set) => {
      const next = new Set(pruneSelection(set, this.allRows()));
      if (checked) {
        next.add(row.key);
      } else {
        next.delete(row.key);
      }
      return next;
    });
  }

  protected toggleAll(checked: boolean): void {
    this.selected.update((set) => {
      const next = new Set(pruneSelection(set, this.allRows()));
      for (const row of this.rows()) {
        if (checked) {
          next.add(row.key);
        } else {
          next.delete(row.key);
        }
      }
      return next;
    });
  }

  protected clearSelection(): void {
    this.selected.set(new Set());
  }

  protected showJob(id: string): void {
    this.activeJob.set(id);
  }

  /** A watched job ended: reload state and jobs. */
  protected jobFinished(state: JobState): void {
    if (state === JobState.SUCCEEDED) {
      this.clearSelection();
    }
    this.reload();
  }

  /** An agent update ended: reload the server (new agent version) and the jobs. */
  protected agentChanged(): void {
    if (!this.server.isLoading()) {
      this.server.reload();
    }
    this.reload();
  }

  /** Enqueues a refresh of the package lists and shows its progress. */
  async refresh(): Promise<void> {
    this.refreshing.set(true);
    try {
      const jobId = await this.api.refreshUpdates(this.serverId());
      this.activeJob.set(jobId);
      this.toast.success(TEXTE.updates.aktualisierenGestartet);
      this.jobs.reload();
    } catch (err) {
      const view = updatesError(err);
      this.toast.error(view.message, { title: TEXTE.updates.ladeFehlerTitel });
    } finally {
      this.refreshing.set(false);
    }
  }

  /** Opens the install dialog and enqueues the installation. */
  async install(): Promise<void> {
    const v = this.view();
    if (!v) {
      return;
    }
    const data: InstallDialogData = {
      serverName: this.serverName(),
      total: v.total,
      security: v.security,
      securityInfoAvailable: v.securityInfoAvailable,
      selectedNames: this.rowsInSelection(),
      canReboot: this.isAdmin(),
    };
    const ref = this.dialog.open<InstallChoice>(InstallDialog, { data });
    const choice = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (!choice) {
      return;
    }
    this.installing.set(true);
    try {
      const jobId = await this.stepUp.run(() =>
        this.api.installUpdates({ serverId: this.serverId(), ...choice }),
      );
      this.activeJob.set(jobId);
      this.toast.success(
        choice.scheduleAt
          ? TEXTE.updates.installGeplant(formatDateTime(choice.scheduleAt, this.locale))
          : TEXTE.updates.installGestartet,
      );
      this.jobs.reload();
    } catch (err) {
      this.reportError(err, TEXTE.updates.installFehler);
    } finally {
      this.installing.set(false);
    }
  }

  /** Asks for the server name and enqueues a reboot (fresh second factor on demand). */
  async reboot(): Promise<void> {
    const name = this.serverName();
    if (!name) {
      return;
    }
    const D = TEXTE.updates.rebootDialog;
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: D.titel(name),
        body: D.text,
        confirmLabel: D.bestaetigen,
        cancelLabel: D.abbrechen,
        danger: true,
        requireText: name,
        requireLabel: D.feld,
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return;
    }
    this.rebooting.set(true);
    try {
      const jobId = await this.stepUp.run(() =>
        this.api.rebootServer(this.serverId(), name, this.settings.reboot.delaySeconds),
      );
      this.activeJob.set(jobId);
      this.toast.success(TEXTE.updates.rebootGestartet);
      this.jobs.reload();
    } catch (err) {
      this.reportError(err, TEXTE.updates.rebootFehler);
    } finally {
      this.rebooting.set(false);
    }
  }

  /** Install names of the selected rows, in table order. */
  private rowsInSelection(): string[] {
    const selection = this.selection();
    return this.allRows()
      .filter((row) => selection.has(row.key))
      .map((row) => row.installName);
  }

  private reportError(err: unknown, title: string): void {
    if (err instanceof StepUpCanceledError) {
      this.toast.error(TEXTE.updates.fehler.zweiterFaktor, { title });
      return;
    }
    this.toast.error(updatesError(err).message, { title });
  }
}
