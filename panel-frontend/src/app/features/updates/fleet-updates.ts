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
import { FormField, debounce, form, validate } from '@angular/forms/signals';
import { Router, RouterLink } from '@angular/router';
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
  ZNum,
  ZPageHeader,
  ZPanel,
  ZPanelActions,
  ZSegment,
  ZSkeleton,
  ZSortHeader,
  ZTable,
  ZTableContainer,
  ZToast,
  ZTooltip,
  type ZSegmentOption,
  type ZSort,
} from 'zenit-ui';
import type { Rollout } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import type { UpdateAgentsResponse } from '../../../gen/zenitdeck/api/v1/updates_pb';
import { ServerApi } from '../../core/api/server-api';
import type { Labels } from '../../core/api/server-api';
import { Session } from '../../core/auth/session';
import { formatNumber } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { fieldError } from '../../shared/forms';
import { parseLabelFilter, sameLabels } from '../../shared/label-editor/labels';
import { rolloutName } from '../rollouts/rollout-view';
import { StartRolloutDialog, type StartRolloutDialogData } from '../rollouts/start-rollout-dialog';
import { AgentUpdateFlow } from './agent-update-flow';
import { AgentUpdateResults } from './agent-update-results';
import { agentInfoById, type AgentInfo } from './agent-versions';
import {
  filterFleetRows,
  fleetSummary,
  runLimited,
  sortFleetRows,
  toFleetRows,
  type FleetFilter,
  type FleetRow,
} from './fleet-rows';
import { UpdatesApi } from './updates-api';
import { updatesError } from './updates-errors';
import { UPDATES_SETTINGS } from './updates-settings';
import { TEXTE } from '../../i18n/texte';

/**
 * Fleet overview "Updates" (route e.g. `/updates`): every server with the
 * number of security and total updates, pending reboot, agent connection and
 * the time of the last refresh; filterable by labels (sent to the panel) and
 * by view, sortable, with a bulk "refresh package lists" for the selected or
 * all visible servers (operator), and "Rollout starten" to install updates,
 * restart a unit or reboot the selected (or visible) servers in batches.
 * The column "Agent-Version" shows each agent's version and marks agents
 * older than the newest agent of the fleet; "Agent aktualisieren" (operator)
 * starts an agent self-update for the selected servers and lists the
 * outcome per server with the live progress of its job.
 */
@Component({
  selector: 'app-fleet-updates',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    AgentUpdateResults,
    FormField,
    RouterLink,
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
    ZNum,
    ZPageHeader,
    ZPanel,
    ZPanelActions,
    ZSegment,
    ZSkeleton,
    ZSortHeader,
    ZTable,
    ZTableContainer,
    ZTooltip,
  ],
  templateUrl: './fleet-updates.html',
})
export class FleetUpdates {
  private readonly api = inject(UpdatesApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly settings = inject(UPDATES_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;
  private readonly router = inject(Router);
  private readonly session = inject(Session);
  private readonly serverApi = inject(ServerApi);
  private readonly agentFlow = inject(AgentUpdateFlow);
  protected readonly canWrite = this.session.canWrite;
  protected readonly startRolloutLabel = TEXTE.rollouts.start.button;

  protected readonly T = TEXTE.updates.flotte;
  protected readonly A = TEXTE.updates.agent;
  protected readonly fieldError = fieldError;
  protected readonly skeletonRows = [0, 1, 2, 3];
  protected readonly refreshSeconds = Math.round(this.settings.fleetRefreshMs / 1000);
  protected readonly viewOptions: ZSegmentOption[] = [
    { value: 'all', label: TEXTE.updates.flotte.ansicht.alle },
    { value: 'security', label: TEXTE.updates.flotte.ansicht.sicherheit },
    { value: 'reboot', label: TEXTE.updates.flotte.ansicht.neustart },
  ];

  protected readonly viewFilter = signal<string>('all');
  protected readonly sort = signal<ZSort | null>(null);
  private readonly now = signal(new Date());
  private readonly selected = signal<ReadonlySet<string>>(new Set());
  protected readonly bulkBusy = signal(false);
  protected readonly agentBusy = signal(false);
  /** Answer of the last UpdateAgents call, shown below the table. */
  protected readonly agentResult = signal<UpdateAgentsResponse | undefined>(undefined);

  protected readonly filterModel = signal({ filter: '' });
  protected readonly filterForm = form(this.filterModel, (p) => {
    debounce(p.filter, 300);
    validate(p.filter, ({ value }) => {
      const result = parseLabelFilter(value());
      return result.ok
        ? undefined
        : {
            kind: 'labelFilter',
            message: TEXTE.updates.flotte.filterUngueltig(result.invalidEntry),
          };
    });
  });

  /** The selector sent to the panel; an invalid filter keeps the last valid one. */
  protected readonly selector = linkedSignal<ReturnType<typeof parseLabelFilter>, Labels>({
    source: () => parseLabelFilter(this.filterModel().filter),
    computation: (result, previous) => (result.ok ? result.labels : (previous?.value ?? {})),
    equal: sameLabels,
  });

  protected readonly servers = resource({
    params: () => ({ labels: this.selector() }),
    loader: ({ params, abortSignal }) =>
      this.api.listUpdates({ labels: params.labels, summaryOnly: true }, abortSignal),
  });

  /** All servers, for the agent versions; failures leave the column empty. */
  private readonly agents = resource({
    loader: ({ abortSignal }) => this.serverApi.listServers({}, abortSignal),
  });

  /** Agent information per server id, compared with the newest agent of the fleet. */
  protected readonly agentInfo = computed<ReadonlyMap<string, AgentInfo>>(() =>
    this.agents.hasValue() ? agentInfoById(this.agents.value()) : new Map(),
  );

  private readonly allRows = computed(() =>
    this.servers.hasValue() ? toFleetRows(this.servers.value(), this.now(), this.locale) : [],
  );

  protected readonly rows = computed(() =>
    sortFleetRows(filterFleetRows(this.allRows(), this.viewFilter() as FleetFilter), this.sort()),
  );

  /** Selected ids that are still visible. */
  protected readonly selection = computed(() => {
    const visible = new Set(this.rows().map((r) => r.id));
    return new Set([...this.selected()].filter((id) => visible.has(id)));
  });

  protected readonly selectAll = computed(() => {
    const n = this.selection().size;
    const total = this.rows().length;
    return { checked: total > 0 && n === total, indeterminate: n > 0 && n < total };
  });

  protected readonly subtitle = computed(() => {
    const s = fleetSummary(this.allRows());
    return this.T.untertitel(s.servers, s.security, s.reboot);
  });

  protected readonly filterActive = computed(
    () => this.viewFilter() !== 'all' || Object.keys(this.selector()).length > 0,
  );

  protected readonly countText = computed(() =>
    this.T.anzahl(this.rows().length, this.allRows().length),
  );

  protected readonly loadError = computed(() => {
    const err = this.servers.error();
    return err ? updatesError(err) : undefined;
  });

  constructor() {
    if (this.settings.fleetRefreshMs > 0) {
      const timer = setInterval(() => this.reload(), this.settings.fleetRefreshMs);
      inject(DestroyRef).onDestroy(() => clearInterval(timer));
    }
  }

  protected reload(): void {
    this.now.set(new Date());
    if (!this.servers.isLoading()) {
      this.servers.reload();
    }
    this.reloadAgents();
  }

  protected reloadAgents(): void {
    if (!this.agents.isLoading()) {
      this.agents.reload();
    }
  }

  /** Starts an agent self-update for the selected servers and shows the outcome. */
  async updateAgents(): Promise<void> {
    const selection = this.selection();
    const info = this.agentInfo();
    const servers = this.rows()
      .filter((r) => selection.has(r.id))
      .map((r) => ({ id: r.id, name: r.name, version: info.get(r.id)?.version ?? '' }));
    if (servers.length === 0) {
      return;
    }
    this.agentBusy.set(true);
    try {
      const res = await this.agentFlow.run(servers);
      if (res) {
        this.agentResult.set(res);
        this.selected.set(new Set());
      }
    } finally {
      this.agentBusy.set(false);
    }
  }

  protected resetFilter(): void {
    this.viewFilter.set('all');
    this.filterForm().reset({ filter: '' });
    this.filterModel.set({ filter: '' });
  }

  protected number(value: number): string {
    return formatNumber(value, this.locale);
  }

  protected isSelected(row: FleetRow): boolean {
    return this.selection().has(row.id);
  }

  protected toggle(row: FleetRow, checked: boolean): void {
    this.selected.update((set) => {
      const next = new Set(set);
      if (checked) {
        next.add(row.id);
      } else {
        next.delete(row.id);
      }
      return next;
    });
  }

  protected toggleAll(checked: boolean): void {
    this.selected.set(checked ? new Set(this.rows().map((r) => r.id)) : new Set());
  }

  /** Opens "Rollout starten" for the visible servers (the selection preselected) and opens the rollout. */
  async startRollout(): Promise<void> {
    const rows = this.rows();
    if (rows.length === 0) {
      return;
    }
    const ref = this.dialog.open<Rollout, StartRolloutDialogData>(StartRolloutDialog, {
      data: {
        servers: rows.map((r) => ({ id: r.id, name: r.name })),
        selectedServerIds:
          this.selection().size > 0 ? [...this.selection()] : rows.map((r) => r.id),
        canReboot: this.session.isAdmin(),
      },
    });
    const rollout = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (rollout) {
      this.toast.success(TEXTE.rollouts.start.gestartet(rolloutName(rollout)));
      void this.router.navigate(['/rollouts', rollout.id]);
    }
  }

  /** Refreshes the package lists of the selected servers, or of all visible ones without a selection. */
  async bulkRefresh(): Promise<void> {
    const ids = this.selection().size > 0 ? [...this.selection()] : this.rows().map((r) => r.id);
    if (ids.length === 0) {
      return;
    }
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: this.T.aktualisierenBestaetigenTitel(ids.length),
        body: this.T.aktualisierenBestaetigenText,
        confirmLabel: this.T.aktualisierenBestaetigen,
        cancelLabel: this.T.abbrechen,
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return;
    }
    this.bulkBusy.set(true);
    try {
      const results = await runLimited(ids, this.settings.bulkRefreshConcurrency, (id) =>
        this.api.refreshUpdates(id),
      );
      const failed = results.filter((r) => !r.ok);
      const ok = results.length - failed.length;
      if (failed.length === 0) {
        this.toast.success(this.T.aktualisierenErgebnis(ok, 0));
      } else {
        const first = failed[0];
        const detail = first.ok ? '' : updatesError(first.error).message;
        this.toast.error(`${this.T.aktualisierenErgebnis(ok, failed.length)} ${detail}`.trim(), {
          title: this.T.aktualisierenFehlerTitel,
        });
      }
      this.selected.set(new Set());
      this.reload();
    } finally {
      this.bulkBusy.set(false);
    }
  }
}
