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
import { FormField, debounce, form, maxLength } from '@angular/forms/signals';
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
  ZPanel,
  ZPanelActions,
  ZSegment,
  ZSkeleton,
  ZSortHeader,
  ZTable,
  ZTableContainer,
  ZToast,
  ZTooltip,
  Z_MENU,
  type ZSegmentOption,
  type ZSort,
} from 'zenit-ui';
import type { Unit } from '../../../gen/zenitdeck/agent/v1/services_pb';
import { ServerApi } from '../../core/api/server-api';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { capabilityState, mayRequest } from '../../shared/capabilities/capability-state';
import { fieldError } from '../../shared/forms';
import { ServicesApi } from './services-api';
import { servicesError } from './services-errors';
import { SERVICES_SETTINGS } from './services-settings';
import { UnitDetail } from './unit-detail';
import {
  CONFIRMED_OPS,
  UNIT_OPERATIONS,
  filterUnitRows,
  replaceUnit,
  sortUnitRows,
  toUnitRows,
  type UnitOp,
  type UnitRow,
  type UnitStateFilter,
} from './unit-rows';
import { TEXTE } from '../../i18n/texte';

/** Operations that go below the separator of the row menu. */
const DESTRUCTIVE: ReadonlySet<UnitOp> = new Set<UnitOp>(['stop', 'disable']);

/**
 * "Dienste" tab of the server detail page: the systemd units of a server as
 * a filterable, sortable table with start/stop/restart/reload/enable/disable
 * per row (stop and disable are confirmed first), and below it the details
 * and the journal of the selected unit.
 *
 * Inputs: `serverId` and `canWrite` (operator or admin; without it the row
 * actions are hidden, the panel enforces the role anyway).
 *
 * The tab loads the server first: if its agent announced capabilities without
 * "services" (local policy, SECURITY 4.3), it requests nothing and shows a
 * notice instead of the list. Unknown capabilities (agent never connected,
 * server not loadable) leave the decision to the agent.
 */
@Component({
  selector: 'app-services-tab',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    CdkMenuTrigger,
    FormField,
    UnitDetail,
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
    ZPanel,
    ZPanelActions,
    ZSegment,
    ZSkeleton,
    ZSortHeader,
    ZTable,
    ZTableContainer,
    ZTooltip,
    Z_MENU,
  ],
  templateUrl: './services-tab.html',
})
export class ServicesTab {
  /** Server whose units are shown. */
  readonly serverId = input.required<string>();
  /** True if the user may control units (role operator or admin). */
  readonly canWrite = input(false);

  private readonly api = inject(ServicesApi);
  private readonly serverApi = inject(ServerApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly locale = inject(APP_SETTINGS).locale;
  private readonly settings = inject(SERVICES_SETTINGS);

  protected readonly T = TEXTE.dienste;
  protected readonly fieldError = fieldError;
  protected readonly skeletonRows = [0, 1, 2, 3];
  protected readonly refreshSeconds = Math.round(this.settings.unitListRefreshMs / 1000);
  protected readonly stateOptions: ZSegmentOption[] = [
    { value: 'all', label: TEXTE.dienste.filter.alle },
    { value: 'active', label: TEXTE.dienste.filter.aktiv },
    { value: 'failed', label: TEXTE.dienste.filter.fehlgeschlagen },
    { value: 'inactive', label: TEXTE.dienste.filter.inaktiv },
  ];

  protected readonly stateFilter = signal<string>('all');
  protected readonly sort = signal<ZSort | null>({ key: 'name', direction: 'asc' });
  protected readonly searchModel = signal({ search: '' });
  protected readonly searchForm = form(this.searchModel, (p) => {
    debounce(p.search, 200);
    maxLength(p.search, this.settings.searchMaxLength, {
      message: TEXTE.dienste.sucheZuLang(this.settings.searchMaxLength),
    });
  });

  /** Unit whose details are open. */
  protected readonly selected = linkedSignal<string, string | undefined>({
    source: this.serverId,
    computation: () => undefined,
  });
  /** Bumped after an operation on the selected unit, so its status reloads. */
  protected readonly detailRevision = linkedSignal<string, number>({
    source: this.serverId,
    computation: () => 0,
  });
  /** Units with an operation in flight. */
  protected readonly busy = linkedSignal<string, ReadonlySet<string>>({
    source: this.serverId,
    computation: () => new Set(),
  });
  /** Reference time of the "since" column, advanced with every refresh. */
  private readonly now = signal(new Date());

  /** The server, for the capabilities its agent announced. */
  private readonly server = resource({
    params: () => ({ serverId: this.serverId() }),
    loader: ({ params, abortSignal }) => this.serverApi.getServer(params.serverId, abortSignal),
  });

  /** State of the capability "services" of the server. */
  protected readonly capability = computed(() => capabilityState(this.server, 'services'));
  /** The local agent policy switched the capability off: nothing is requested. */
  protected readonly policyDisabled = computed(() => this.capability() === 'disabled');
  /** True while the units are being loaded or the capabilities are not yet known. */
  protected readonly loading = computed(
    () => !this.units.hasValue() && (this.units.isLoading() || this.capability() === 'pending'),
  );

  protected readonly units = resource({
    params: () => (mayRequest(this.capability()) ? { serverId: this.serverId() } : undefined),
    loader: ({ params, abortSignal }) => this.api.listUnits(params.serverId, {}, abortSignal),
  });

  /** The loaded list, patched with the results of operations and detail loads. */
  private readonly unitList = linkedSignal<Unit[]>(() =>
    this.units.hasValue() ? this.units.value() : [],
  );

  private readonly allRows = computed(() => toUnitRows(this.unitList(), this.now(), this.locale));

  protected readonly rows = computed(() => {
    const search = this.searchModel().search;
    const valid = search.length <= this.settings.searchMaxLength;
    const filtered = filterUnitRows(
      this.allRows(),
      this.stateFilter() as UnitStateFilter,
      valid ? search : '',
    );
    return sortUnitRows(filtered, this.sort());
  });

  protected readonly filterActive = computed(
    () => this.stateFilter() !== 'all' || this.searchModel().search.trim() !== '',
  );

  protected readonly countText = computed(() =>
    TEXTE.dienste.anzahl(this.rows().length, this.allRows().length),
  );

  protected readonly loadError = computed(() => {
    const err = this.units.error();
    return err ? servicesError(err) : undefined;
  });

  constructor() {
    if (this.settings.unitListRefreshMs > 0) {
      const timer = setInterval(() => this.refresh(), this.settings.unitListRefreshMs);
      inject(DestroyRef).onDestroy(() => clearInterval(timer));
    }
  }

  /** Reloads the list unless a load is already running. */
  protected refresh(): void {
    this.now.set(new Date());
    if (mayRequest(this.capability()) && !this.units.isLoading()) {
      this.units.reload();
    }
  }

  protected resetFilter(): void {
    this.stateFilter.set('all');
    this.searchForm().reset({ search: '' });
    this.searchModel.set({ search: '' });
  }

  protected select(row: UnitRow): void {
    this.selected.set(this.selected() === row.name ? undefined : row.name);
  }

  /** Takes over the detailed status (memory, restarts) the detail view loaded. */
  protected detailLoaded(unit: Unit): void {
    this.unitList.update((list) => replaceUnit(list, unit));
  }

  protected opLabel(op: UnitOp): string {
    return TEXTE.dienste.operationen[op];
  }

  protected safeOps(row: UnitRow): UnitOp[] {
    return row.ops.filter((op) => !DESTRUCTIVE.has(op));
  }

  protected destructiveOps(row: UnitRow): UnitOp[] {
    return row.ops.filter((op) => DESTRUCTIVE.has(op));
  }

  protected opIcon(op: UnitOp): string {
    return OP_ICONS[op];
  }

  protected isBusy(name: string): boolean {
    return this.busy().has(name);
  }

  /** Runs an operation on a unit, after a confirmation for stop and disable. */
  async run(row: UnitRow, op: UnitOp): Promise<void> {
    const serverId = this.serverId();
    if (CONFIRMED_OPS.has(op) && !(await this.confirm(row.name, op))) {
      return;
    }
    if (serverId !== this.serverId()) {
      return;
    }
    const name = row.name;
    this.busy.update((set) => new Set(set).add(name));
    try {
      const unit = await this.api.controlUnit(serverId, name, UNIT_OPERATIONS[op]);
      if (serverId !== this.serverId()) {
        return;
      }
      if (unit) {
        this.unitList.update((list) => replaceUnit(list, unit));
      }
      this.toast.success(TEXTE.dienste.erfolg[op](name));
      if (this.selected() === name) {
        this.detailRevision.update((n) => n + 1);
      }
    } catch (err) {
      if (serverId === this.serverId()) {
        const view = servicesError(err);
        this.toast.error(view.message, { title: TEXTE.dienste.fehlerTitel[op](name) });
      }
    } finally {
      if (serverId === this.serverId()) {
        this.busy.update((set) => {
          const next = new Set(set);
          next.delete(name);
          return next;
        });
      }
    }
  }

  private confirm(name: string, op: UnitOp): Promise<boolean> {
    const B = TEXTE.dienste.bestaetigen;
    const config =
      op === 'stop'
        ? { title: B.stopTitel(name), body: B.stopText, confirmLabel: B.stopKnopf }
        : { title: B.disableTitel(name), body: B.disableText, confirmLabel: B.disableKnopf };
    return firstValueFrom(
      this.dialog.confirm({ ...config, cancelLabel: B.abbrechen, danger: true }),
      { defaultValue: false },
    );
  }
}

const OP_ICONS: Readonly<Record<UnitOp, string>> = {
  start: 'play_arrow',
  stop: 'stop',
  restart: 'restart_alt',
  reload: 'sync',
  enable: 'toggle_on',
  disable: 'toggle_off',
};
