import { CdkMenuTrigger } from '@angular/cdk/menu';
import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  effect,
  inject,
  input,
  output,
  signal,
  untracked,
} from '@angular/core';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZEmptyState,
  ZIcon,
  ZInput,
  ZInputGroup,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZTooltip,
  Z_MENU,
  type ZBadgeStatus,
} from 'zenit-ui';
import type { K8sTableColumn } from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import { formatRelative } from '../../core/format';
import { abortableSleep } from '../../core/metrics/live-feed';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { onVisibleInterval } from '../../core/visibility';
import { explorerError } from './explorer-errors';
import { K8sExplorerApi } from './k8s-explorer-api';
import { K8S_EXPLORER_SETTINGS } from './k8s-explorer-settings';
import { specReplicas } from './object-view';
import { ResourceActions } from './resource-actions';
import { ResourceTable, type TableMode, type TableRow } from './resource-table';
import { can, canRestart, canScale, isUnwatchable, type ResourceType } from './resource-types';
import { TEXTE } from '../../i18n/texte';

/** A column as the table renders it. */
export interface ViewColumn {
  readonly label: string;
  /** Index into the row cells; -1 for the synthetic namespace column. */
  readonly index: number;
  readonly kind: 'name' | 'namespace' | 'age' | 'text';
}

/** Identifies an object of the listed type. */
export interface ObjectKey {
  readonly namespace: string;
  readonly name: string;
}

/**
 * Columns shown by default: the priority 0 columns of the server table,
 * plus a namespace column when a namespaced type is listed across all
 * namespaces (the server table has none).
 */
export function viewColumns(
  columns: readonly K8sTableColumn[],
  namespaced: boolean,
  allNamespaces: boolean,
): ViewColumn[] {
  const T = TEXTE.k8sExplorer.liste;
  const out: ViewColumn[] = [];
  columns.forEach((col, index) => {
    if (col.priority > 0) {
      return;
    }
    const lower = col.name.toLowerCase();
    const kind =
      col.format === 'name' || lower === 'name'
        ? 'name'
        : lower === 'namespace'
          ? 'namespace'
          : lower === 'age' || col.type === 'date'
            ? 'age'
            : 'text';
    out.push({ label: kind === 'age' ? T.alterSpalte : col.name, index, kind });
  });
  if (out.length === 0) {
    out.push({ label: 'Name', index: -2, kind: 'name' });
  }
  if (namespaced && allNamespaces && !out.some((c) => c.kind === 'namespace')) {
    out.splice(1, 0, { label: T.namespaceSpalte, index: -1, kind: 'namespace' });
  }
  return out;
}

/** Badge of the table state. */
export function modeView(mode: TableMode): { text: string; badge: ZBadgeStatus } {
  const Z = TEXTE.k8sExplorer.zustand;
  switch (mode) {
    case 'loading':
      return { text: Z.laedt, badge: 'neutral' };
    case 'syncing':
      return { text: Z.synchronisiert, badge: 'info' };
    case 'live':
      return { text: Z.live, badge: 'success' };
    case 'reconnecting':
      return { text: Z.verbindet, badge: 'warning' };
    case 'polling':
      return { text: Z.abfrage, badge: 'info' };
    case 'failed':
      return { text: Z.fehler, badge: 'danger' };
    default:
      return { text: Z.gestoppt, badge: 'neutral' };
  }
}

/**
 * Live table of one resource type (ListResources for the server table,
 * WatchResources for changes, see {@link ResourceTable}). The name opens the
 * detail; the row menu offers details, scale, restart and delete (operators,
 * not on readonly clusters, only where the resource supports the verb).
 */
@Component({
  selector: 'app-k8s-resource-list',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    CdkMenuTrigger,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyState,
    ZIcon,
    ZInput,
    ZInputGroup,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZTable,
    ZTableContainer,
    ZTooltip,
    Z_MENU,
  ],
  template: `
    <div class="z-stack">
      @if (table.mode() === 'failed' && loadError(); as error) {
        <z-alert status="danger" icon="error" [title]="T.ladeFehler" data-testid="k8s-list-error">
          {{ error.message }}
          @if (error.detail) {
            <span class="mono-sm">{{ error.detail }}</span>
          }
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="restart()">
            {{ TX.erneutLaden }}
          </button>
        </z-alert>
      }
      <z-panel [title]="title()" headingLevel="3" flush [busy]="table.mode() === 'loading'">
        <ng-container zPanelActions>
          <z-badge [status]="mode().badge" dot data-testid="k8s-table-mode">{{
            mode().text
          }}</z-badge>
          <form class="z-cluster" novalidate (submit)="applySelector($event)">
            <z-input-group icon="filter_list">
              <input
                zInput
                mono
                type="search"
                [attr.aria-label]="T.selektor"
                [attr.aria-invalid]="selectorInvalid() ? 'true' : null"
                [placeholder]="T.selektorPlatzhalter"
                [zTooltip]="selectorInvalid() ? T.selektorUngueltig : T.selektor"
                [value]="selectorDraft()"
                (input)="selectorDraft.set($any($event.target).value)"
              />
            </z-input-group>
            <button zBtn="secondary" size="sm" type="submit" [disabled]="selectorInvalid()">
              {{ T.anwenden }}
            </button>
          </form>
          <button
            zBtn="ghost"
            iconOnly
            size="sm"
            type="button"
            [attr.aria-label]="TX.neuLaden"
            (click)="restart()"
          >
            <z-icon name="refresh" />
          </button>
        </ng-container>

        @if (table.mode() === 'loading' && rows().length === 0) {
          <z-table-container [ariaLabel]="T.laedt">
            <table zTable>
              <tbody>
                @for (row of skeletonRows; track row) {
                  <tr>
                    <td><z-skeleton width="160px" /></td>
                    <td><z-skeleton width="80px" /></td>
                    <td><z-skeleton width="64px" /></td>
                  </tr>
                }
              </tbody>
            </table>
          </z-table-container>
        } @else if (rows().length === 0 && table.mode() !== 'failed') {
          <z-empty-state [title]="T.leerTitel(type().label)">{{ T.leerText }}</z-empty-state>
        } @else if (rows().length > 0) {
          <z-table-container [ariaLabel]="T.region(type().label)">
            <table zTable>
              <thead>
                <tr>
                  @for (col of columns(); track $index) {
                    <th>{{ col.label }}</th>
                  }
                  <th>
                    <span class="z-visually-hidden">{{ T.aktionen }}</span>
                  </th>
                </tr>
              </thead>
              <tbody>
                @for (row of rows(); track row.uid) {
                  <tr data-testid="k8s-resource-row" [attr.aria-busy]="row.stale ? 'true' : null">
                    @for (col of columns(); track $index) {
                      @switch (col.kind) {
                        @case ('name') {
                          <td>
                            <button
                              zBtn="ghost"
                              size="sm"
                              type="button"
                              class="mono-sm"
                              [attr.aria-label]="T.oeffnen(row.name)"
                              (click)="open.emit({ namespace: row.namespace, name: row.name })"
                            >
                              {{ row.name }}
                            </button>
                          </td>
                        }
                        @case ('namespace') {
                          <td class="mono-sm">{{ row.namespace }}</td>
                        }
                        @case ('age') {
                          <td>{{ age(row, col.index) }}</td>
                        }
                        @default {
                          <td class="mono-sm">{{ row.cells[col.index] }}</td>
                        }
                      }
                    }
                    <td>
                      <button
                        zBtn="ghost"
                        iconOnly
                        size="sm"
                        type="button"
                        [attr.aria-label]="T.weitereAktionen(row.name)"
                        [loading]="busy() === row.uid"
                        [cdkMenuTriggerFor]="rowMenu"
                      >
                        <z-icon name="more_vert" />
                      </button>
                      <ng-template #rowMenu>
                        <z-menu>
                          <button
                            zMenuItem
                            icon="info"
                            (triggered)="open.emit({ namespace: row.namespace, name: row.name })"
                          >
                            {{ A.details }}
                          </button>
                          @if (canChange()) {
                            @if (scalable()) {
                              <button zMenuItem icon="unfold_more" (triggered)="scale(row)">
                                {{ A.skalieren }}
                              </button>
                            }
                            @if (restartable()) {
                              <button zMenuItem icon="restart_alt" (triggered)="restartObject(row)">
                                {{ A.neustart }}
                              </button>
                            }
                            @if (deletable()) {
                              <z-menu-separator />
                              <button zMenuItem icon="delete" danger (triggered)="remove(row)">
                                {{ A.loeschen }}
                              </button>
                            }
                          }
                        </z-menu>
                      </ng-template>
                    </td>
                  </tr>
                }
              </tbody>
            </table>
          </z-table-container>
        }
        @if (table.continueToken()) {
          <div class="z-cluster k8s-list__more">
            <span class="body-sm z-muted">{{ T.unvollstaendig }}</span>
            <button
              zBtn="secondary"
              size="sm"
              type="button"
              [loading]="table.loadingMore()"
              (click)="table.loadMore()"
            >
              {{ T.mehrLaden }}
            </button>
          </div>
        }
      </z-panel>
      @if (table.masked()) {
        <p class="caption z-subtle">{{ T.maskiert }}</p>
      }
    </div>
  `,
  styles: `
    .k8s-list__more {
      padding: var(--space-3) var(--space-4);
    }
  `,
})
export class ResourceList {
  readonly clusterId = input.required<string>();
  readonly type = input.required<ResourceType>();
  /** Empty: all namespaces (namespaced types) or cluster-scoped type. */
  readonly namespace = input('');
  /** True if the user may change objects (operator, cluster not readonly). */
  readonly canChange = input(false);
  /** Emits the object to show in the detail view. */
  readonly open = output<ObjectKey>();

  private readonly api = inject(K8sExplorerApi);
  private readonly actions = inject(ResourceActions);
  private readonly settings = inject(K8S_EXPLORER_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly T = TEXTE.k8sExplorer.liste;
  protected readonly TX = TEXTE.k8sExplorer;
  protected readonly A = TEXTE.k8sExplorer.aktionen;
  protected readonly skeletonRows = [1, 2, 3];
  private readonly selectorPattern = new RegExp(this.settings.labelSelectorPattern);

  protected readonly selectorDraft = signal('');
  protected readonly selector = signal('');
  protected readonly busy = signal('');
  private readonly now = signal(new Date());

  protected readonly table = new ResourceTable(
    {
      list: (token, signal) =>
        this.api.list(
          this.clusterId(),
          this.type().gvr,
          {
            namespace: this.effectiveNamespace(),
            labelSelector: this.selector(),
            limit: this.settings.listLimit,
            continueToken: token,
          },
          signal,
        ),
      watch: (signal) =>
        this.api.watch(
          this.clusterId(),
          this.type().gvr,
          this.effectiveNamespace(),
          this.selector(),
          signal,
        ),
      canWatch: () => !isUnwatchable(this.type(), this.settings),
      sleep: abortableSleep,
    },
    this.settings.watch,
  );

  private readonly effectiveNamespace = computed(() =>
    this.type().namespaced ? this.namespace() : '',
  );
  protected readonly rows = computed(() => this.table.rows());
  protected readonly columns = computed(() =>
    viewColumns(this.table.columns(), this.type().namespaced, this.effectiveNamespace() === ''),
  );
  protected readonly mode = computed(() => modeView(this.table.mode()));
  protected readonly title = computed(() => {
    const n = this.rows().length;
    return n > 0 ? `${this.type().label} · ${this.T.anzahl(n)}` : this.type().label;
  });
  protected readonly loadError = computed(() => {
    const err = this.table.error();
    return err ? explorerError(err) : undefined;
  });
  protected readonly selectorInvalid = computed(
    () => !this.selectorPattern.test(this.selectorDraft()),
  );
  protected readonly scalable = computed(() => canScale(this.type()));
  protected readonly restartable = computed(() => canRestart(this.type(), this.settings));
  protected readonly deletable = computed(() => can(this.type(), 'delete'));

  constructor() {
    // The deps read the inputs lazily: restart list and watch on every change.
    effect(() => {
      this.type();
      this.clusterId();
      this.effectiveNamespace();
      this.selector();
      untracked(() => this.table.start());
    });
    const stopTicker = onVisibleInterval(30_000, () => this.now.set(new Date()));
    inject(DestroyRef).onDestroy(() => {
      stopTicker();
      this.table.stop();
    });
  }

  protected restart(): void {
    this.table.start();
  }

  protected applySelector(event: Event): void {
    event.preventDefault();
    if (!this.selectorInvalid()) {
      this.selector.set(this.selectorDraft().trim());
    }
  }

  protected age(row: TableRow, index: number): string {
    return row.createdAt
      ? formatRelative(row.createdAt, this.now(), this.locale)
      : (row.cells[index] ?? '');
  }

  protected async scale(row: TableRow): Promise<void> {
    await this.run(row, () => this.actions.scale(this.target(row), specReplicas(row.object)));
  }

  protected async restartObject(row: TableRow): Promise<void> {
    await this.run(row, () => this.actions.restart(this.target(row)));
  }

  protected async remove(row: TableRow): Promise<void> {
    await this.run(row, () => this.actions.delete(this.target(row)));
  }

  private target(row: TableRow) {
    return {
      clusterId: this.clusterId(),
      type: this.type(),
      namespace: row.namespace,
      name: row.name,
    };
  }

  private async run(row: TableRow, action: () => Promise<boolean>): Promise<void> {
    this.busy.set(row.uid);
    try {
      await action();
    } finally {
      this.busy.set('');
    }
  }
}
