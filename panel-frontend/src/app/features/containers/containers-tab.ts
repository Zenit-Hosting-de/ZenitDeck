import { CdkMenuTrigger } from '@angular/cdk/menu';
import {
  Component,
  DestroyRef,
  computed,
  inject,
  input,
  linkedSignal,
  resource,
  signal,
} from '@angular/core';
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
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZSortHeader,
  ZSpecList,
  ZTabGroup,
  ZTabPanel,
  ZTable,
  ZTableContainer,
  ZToast,
  ZTooltip,
  Z_MENU,
  type ZSort,
  type ZSpecItem,
} from 'zenit-ui';
import { Role } from '../../../gen/zenitdeck/api/v1/auth_pb';
import type { Container, ContainerRuntimeInfo } from '../../../gen/zenitdeck/api/v1/containers_pb';
import { ServerApi } from '../../core/api/server-api';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { capabilityState, mayRequest } from '../../shared/capabilities/capability-state';
import { ContainerDetail } from './container-detail';
import { ContainerImages } from './images-panel';
import {
  CONFIRMED_OPS,
  filterContainerRows,
  replaceContainer,
  sortContainerRows,
  toContainerRows,
  type ContainerOp,
  type ContainerRow,
} from './container-rows';
import { ContainersApi } from './containers-api';
import { containersError } from './containers-errors';
import { CONTAINERS_SETTINGS } from './containers-settings';
import { RemoveContainerDialog, type RemoveContainerChoice } from './remove-container-dialog';
import { ContainerNetworks, ContainerVolumes } from './resources-panels';
import { TEXTE } from '../../i18n/texte';

/** Role from its proto enum name ("ROLE_ADMIN"); unknown names count as admin (strictest). */
export function roleFromName(name: string): Role {
  const key = name.replace(/^ROLE_/, '') as keyof typeof Role;
  const v = Role[key];
  return typeof v === 'number' ? v : Role.ADMIN;
}

/** Facts of the runtime panel. */
export function runtimeFacts(r: ContainerRuntimeInfo): ZSpecItem[] {
  const T = TEXTE.container.runtime;
  return [
    {
      term: T.art,
      value: r.kind === 'podman' ? 'Podman' : r.kind === 'docker' ? 'Docker' : r.kind,
    },
    { term: T.version, value: r.version || '–', mono: true },
    { term: T.apiVersion, value: r.apiVersion || '–', mono: true },
    { term: T.rootless, value: r.rootless ? T.ja : T.nein },
    {
      term: T.compose,
      value: r.composeAvailable ? r.composeVersion || T.ja : T.nichtVerfuegbar,
      mono: r.composeAvailable,
    },
    { term: T.system, value: [r.os, r.arch].filter((x) => x).join('/') || '–', mono: true },
  ];
}

/** Menu operations below the separator. */
const DESTRUCTIVE: ReadonlySet<ContainerOp> = new Set<ContainerOp>(['stop', 'remove']);

const OP_ICONS: Readonly<Record<ContainerOp, string>> = {
  start: 'play_arrow',
  stop: 'stop',
  restart: 'restart_alt',
  remove: 'delete',
};

/**
 * "Container" tab of the server detail page: container runtime (Docker or
 * Podman), the containers as a searchable, sortable table with
 * start/stop/restart/remove (stop and restart confirmed, remove only after
 * typing the name), details with logs and exec of the selected container,
 * and the images (pull, remove, prune), volumes and networks of the server.
 *
 * Inputs: `serverId` and `role` (the role of the signed-in user; operator
 * and admin see the actions, exec needs `execMinRole`; the panel enforces
 * the roles anyway).
 */
@Component({
  selector: 'app-containers-tab',
  imports: [
    CdkMenuTrigger,
    ContainerDetail,
    ContainerImages,
    ContainerNetworks,
    ContainerVolumes,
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
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZSortHeader,
    ZSpecList,
    ZTabGroup,
    ZTabPanel,
    ZTable,
    ZTableContainer,
    ZTooltip,
    Z_MENU,
  ],
  templateUrl: './containers-tab.html',
})
export class ContainersTab {
  readonly serverId = input.required<string>();
  /** Role of the signed-in user. */
  readonly role = input<Role>(Role.READONLY);

  private readonly api = inject(ContainersApi);
  private readonly serverApi = inject(ServerApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly locale = inject(APP_SETTINGS).locale;
  private readonly settings = inject(CONTAINERS_SETTINGS);

  protected readonly T = TEXTE.container;
  protected readonly skeletonRows = [0, 1, 2];
  protected readonly settingsSearchMax = this.settings.searchMaxLength;
  protected readonly refreshSeconds = Math.round(this.settings.listRefreshMs / 1000);

  protected readonly canWrite = computed(() => this.role() >= Role.OPERATOR);
  protected readonly canExec = computed(
    () => this.role() >= roleFromName(this.settings.execMinRole),
  );

  protected readonly view = signal('containers');
  protected readonly showAll = signal(true);
  protected readonly search = signal('');
  protected readonly sort = signal<ZSort | null>({ key: 'name', direction: 'asc' });
  protected readonly selected = signal<ContainerRow | undefined>(undefined);
  protected readonly detailRevision = signal(0);
  protected readonly busy = signal<ReadonlySet<string>>(new Set());
  private readonly now = signal(new Date());

  /** The server, for the capabilities its agent announced. */
  private readonly server = resource({
    params: () => ({ serverId: this.serverId() }),
    loader: ({ params, abortSignal }) => this.serverApi.getServer(params.serverId, abortSignal),
  });
  /** State of the capability "containers" of the server (local agent policy). */
  private readonly capability = computed(() => capabilityState(this.server, 'containers'));
  /** The local agent policy switched containers off: nothing is requested. */
  protected readonly policyDisabled = computed(() => this.capability() === 'disabled');

  protected readonly runtime = resource({
    params: () => (mayRequest(this.capability()) ? { serverId: this.serverId() } : undefined),
    loader: ({ params, abortSignal }) => this.api.getRuntime(params.serverId, abortSignal),
  });
  /** A runtime was found: lists may be requested. */
  protected readonly hasRuntime = computed(
    () =>
      this.runtime.hasValue() &&
      this.runtime.value().connected &&
      !!this.runtime.value().runtime?.kind,
  );
  protected readonly runtimeFacts = computed(() => {
    const r = this.runtime.hasValue() ? this.runtime.value().runtime : undefined;
    return r ? runtimeFacts(r) : [];
  });

  protected readonly containers = resource({
    params: () =>
      this.hasRuntime() ? { serverId: this.serverId(), all: this.showAll() } : undefined,
    loader: ({ params, abortSignal }) =>
      this.api.listContainers(params.serverId, params.all, abortSignal),
  });
  private readonly list = linkedSignal<Container[]>(() =>
    this.containers.hasValue() ? this.containers.value() : [],
  );
  private readonly allRows = computed(() => toContainerRows(this.list(), this.now(), this.locale));
  protected readonly searchTooLong = computed(
    () => this.search().length > this.settings.searchMaxLength,
  );
  protected readonly rows = computed(() =>
    sortContainerRows(
      filterContainerRows(this.allRows(), this.searchTooLong() ? '' : this.search()),
      this.sort(),
    ),
  );
  protected readonly countText = computed(() =>
    this.T.anzahl(this.rows().length, this.allRows().length),
  );
  protected readonly loading = computed(
    () => !this.containers.hasValue() && this.containers.isLoading(),
  );
  protected readonly loadError = computed(() => {
    const err = this.containers.error() ?? this.runtime.error();
    return err ? containersError(err) : undefined;
  });

  constructor() {
    if (this.settings.listRefreshMs > 0) {
      const timer = setInterval(() => this.refresh(), this.settings.listRefreshMs);
      inject(DestroyRef).onDestroy(() => clearInterval(timer));
    }
  }

  protected refresh(): void {
    this.now.set(new Date());
    if (!this.hasRuntime()) {
      if (!this.runtime.isLoading()) {
        this.runtime.reload();
      }
      return;
    }
    if (!this.containers.isLoading()) {
      this.containers.reload();
    }
  }

  protected select(row: ContainerRow): void {
    this.selected.set(this.selected()?.id === row.id ? undefined : row);
  }

  protected opLabel(op: ContainerOp): string {
    return this.T.operationen[op];
  }
  protected opIcon(op: ContainerOp): string {
    return OP_ICONS[op];
  }
  protected safeOps(row: ContainerRow): ContainerOp[] {
    return row.ops.filter((op) => !DESTRUCTIVE.has(op));
  }
  protected destructiveOps(row: ContainerRow): ContainerOp[] {
    return row.ops.filter((op) => DESTRUCTIVE.has(op));
  }
  protected isBusy(id: string): boolean {
    return this.busy().has(id);
  }

  /** Runs an operation on a container (stop/restart confirmed, remove with name dialog). */
  async run(row: ContainerRow, op: ContainerOp): Promise<void> {
    let removal: RemoveContainerChoice | undefined;
    if (op === 'remove') {
      const ref = this.dialog.open<RemoveContainerChoice>(RemoveContainerDialog, {
        data: { name: row.name, running: row.stateKey === 'running' },
      });
      removal = await firstValueFrom(ref.closed, { defaultValue: undefined });
      if (!removal) {
        return;
      }
    } else if (CONFIRMED_OPS.has(op) && !(await this.confirm(row.name, op))) {
      return;
    }
    this.busy.update((s) => new Set(s).add(row.id));
    try {
      if (removal) {
        await this.api.remove(
          this.serverId(),
          row.id,
          removal.confirmName,
          removal.force,
          removal.removeVolumes,
        );
        this.list.update((l) => l.filter((c) => c.id !== row.id));
        if (this.selected()?.id === row.id) {
          this.selected.set(undefined);
        }
      } else {
        const c = await this.api.act(
          this.serverId(),
          row.id,
          op as 'start' | 'stop' | 'restart',
          this.settings.stopTimeoutSeconds,
        );
        if (c) {
          this.list.update((l) => replaceContainer(l, c));
        }
        if (this.selected()?.id === row.id) {
          this.detailRevision.update((n) => n + 1);
        }
      }
      this.toast.success(this.T.erfolg[op](row.name));
    } catch (err) {
      const v = containersError(err);
      this.toast.error(v.detail ? `${v.message} (${v.detail})` : v.message, {
        title: this.T.fehlerTitel[op](row.name),
      });
    } finally {
      this.busy.update((s) => {
        const next = new Set(s);
        next.delete(row.id);
        return next;
      });
    }
  }

  private confirm(name: string, op: ContainerOp): Promise<boolean> {
    const B = this.T.bestaetigen;
    const config =
      op === 'stop'
        ? { title: B.stopTitel(name), body: B.stopText, confirmLabel: B.stopKnopf }
        : { title: B.restartTitel(name), body: B.restartText, confirmLabel: B.restartKnopf };
    return firstValueFrom(
      this.dialog.confirm({ ...config, cancelLabel: B.abbrechen, danger: op === 'stop' }),
      {
        defaultValue: false,
      },
    );
  }
}
