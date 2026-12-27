import { ChangeDetectionStrategy, Component, computed, inject, input, output, resource, signal } from '@angular/core';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialog,
  ZEmptyState,
  ZField,
  ZIcon,
  ZPanel,
  ZPanelActions,
  ZSelect,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZToast,
  ZTooltip,
} from 'zenit-ui';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { ClustersApi } from '../clusters/clusters-api';
import { SshKeysApi } from '../ssh-keys/ssh-keys-api';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { AccountsApi } from './accounts-api';
import { accountsError } from './accounts-errors';
import {
  addableKeys,
  serverLevelKeys,
  toForeignKeyRows,
  toManagedKeyRows,
  withKey,
  withoutKey,
  type ManagedKeyRow,
  type ServerLevelKeys,
} from './authorized-keys-model';
import { TEXTE } from '../../i18n/texte';

/**
 * The authorized keys of one Linux user on one server: the keys of the
 * ZenitDeck-managed block (desired keys merged with the block as observed,
 * with their origin: server, cluster or inline), the sync state, and the
 * foreign entries outside the block, read-only with fingerprint.
 *
 * With `canEdit` (operator and admin) library keys can be added and
 * server-level keys removed; every change is pushed right away
 * (SetAuthorizedKeys). Keys assigned through a logical cluster are changed
 * in the key library.
 */
@Component({
  selector: 'app-authorized-keys-panel',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyState,
    ZField,
    ZIcon,
    ZPanel,
    ZPanelActions,
    ZSelect,
    ZSkeleton,
    ZTable,
    ZTableContainer,
    ZTooltip,
  ],
  template: `
    <z-panel
      [title]="K.titel(user())"
      headingLevel="3"
      [busy]="keys.isLoading()"
      [attr.aria-label]="keys.isLoading() ? K.laedt : null"
      data-testid="authorized-keys"
    >
      <ng-container zPanelActions>
        <button
          zBtn="ghost"
          iconOnly
          size="sm"
          type="button"
          [attr.aria-label]="K.neuLaden"
          [zTooltip]="K.neuLaden"
          (click)="reload()"
        >
          <z-icon name="refresh" />
        </button>
        <button
          zBtn="ghost"
          iconOnly
          size="sm"
          type="button"
          [attr.aria-label]="K.schliessen"
          (click)="closed.emit()"
        >
          <z-icon name="close" />
        </button>
      </ng-container>

      <div class="z-stack">
        @if (loadError(); as error) {
          <z-alert status="danger" icon="error" [title]="K.ladeFehler">
            {{ error.message }}
            <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="reload()">
              {{ T.erneutLaden }}
            </button>
          </z-alert>
        } @else if (keys.hasValue()) {
          <div class="z-cluster">
            @if (keys.value().inSync) {
              <z-badge status="success" dot data-testid="keys-sync">{{ K.synchron }}</z-badge>
            } @else {
              <z-badge status="warning" dot data-testid="keys-sync">{{ K.abweichung }}</z-badge>
            }
            <span class="caption z-subtle">{{ lastSynced() }}</span>
          </div>
          @if (!keys.value().inSync) {
            <z-alert status="warning" icon="sync_problem">
              {{ K.abweichungText }}
              @if (canEdit()) {
                <button
                  zAlertAction
                  zBtn="secondary"
                  size="sm"
                  type="button"
                  data-testid="keys-resync"
                  [loading]="saving()"
                  (click)="resync()"
                >
                  {{ K.abgleichen }}
                </button>
              }
            </z-alert>
          }
        }

        <h4 class="title-sm">{{ K.verwaltetTitel }}</h4>
        @if (keys.isLoading() && !keys.hasValue()) {
          <z-skeleton width="100%" />
        } @else if (managedRows().length > 0) {
          <z-table-container [ariaLabel]="K.verwaltetRegion">
            <table zTable>
              <thead>
                <tr>
                  <th>{{ K.spalten.name }}</th>
                  <th>{{ K.spalten.typ }}</th>
                  <th>{{ K.spalten.fingerabdruck }}</th>
                  <th>{{ K.spalten.quelle }}</th>
                  <th>{{ K.spalten.status }}</th>
                  @if (canEdit()) {
                    <th>
                      <span class="z-visually-hidden">{{ K.spalten.aktionen }}</span>
                    </th>
                  }
                </tr>
              </thead>
              <tbody>
                @for (row of managedRows(); track row.fingerprint) {
                  <tr data-testid="managed-key-row">
                    <td>
                      <span data-testid="managed-key-name">{{ row.name }}</span>
                      @if (row.comment && row.comment !== row.name) {
                        <span class="caption z-subtle"> · {{ row.comment }}</span>
                      }
                    </td>
                    <td class="z-mono">{{ row.type }}</td>
                    <td class="z-mono">{{ row.fingerprint }}</td>
                    <td>
                      <div class="z-cluster">
                        @for (source of row.sourceTexts; track source) {
                          <z-badge>{{ source }}</z-badge>
                        }
                      </div>
                      @if (row.clusterIds.length > 0) {
                        <span class="caption z-subtle">{{
                          K.ueberCluster(clusterNames(row.clusterIds))
                        }}</span>
                      }
                    </td>
                    <td>
                      <z-badge [status]="row.statusBadge" dot>{{ row.statusText }}</z-badge>
                    </td>
                    @if (canEdit()) {
                      <td>
                        @if (row.removable) {
                          <button
                            zBtn="ghost"
                            iconOnly
                            size="sm"
                            type="button"
                            [attr.aria-label]="K.entfernen(row.name)"
                            [zTooltip]="K.entfernen(row.name)"
                            [disabled]="saving()"
                            (click)="remove(row)"
                          >
                            <z-icon name="delete" />
                          </button>
                        }
                      </td>
                    }
                  </tr>
                }
              </tbody>
            </table>
          </z-table-container>
        } @else if (keys.hasValue()) {
          <z-empty-state [title]="K.verwaltetLeer" />
        }

        @if (canEdit() && keys.hasValue()) {
          @if (libraryError()) {
            <z-alert status="warning" icon="warning">{{ K.bibliothekFehler }}</z-alert>
          } @else if (library.hasValue() && addable().length === 0) {
            <p class="caption z-subtle">{{ K.bibliothekLeer }}</p>
          } @else if (library.hasValue()) {
            <div class="z-cluster">
              <z-field [label]="K.hinzufuegen" for="add-key" [hint]="K.hinzufuegenHinweis">
                <z-select>
                  <select
                    id="add-key"
                    [value]="selectedKey()"
                    (change)="selectedKey.set($any($event.target).value)"
                  >
                    <option value="">{{ K.waehlen }}</option>
                    @for (key of addable(); track key.id) {
                      <option [value]="key.id">{{ key.name }} ({{ key.type }})</option>
                    }
                  </select>
                </z-select>
              </z-field>
              <button
                zBtn="secondary"
                size="sm"
                type="button"
                data-testid="add-key"
                [disabled]="!selectedKey()"
                [loading]="saving()"
                (click)="add()"
              >
                <z-icon name="add" />{{ K.hinzufuegenKnopf }}
              </button>
            </div>
          }
        }

        <h4 class="title-sm">{{ K.fremdTitel }}</h4>
        <p class="caption z-subtle">{{ K.fremdHinweis }}</p>
        @if (foreignRows().length > 0) {
          <z-table-container [ariaLabel]="K.fremdRegion">
            <table zTable>
              <thead>
                <tr>
                  <th>{{ K.spalten.typ }}</th>
                  <th>{{ K.spalten.fingerabdruck }}</th>
                  <th>{{ K.spalten.kommentar }}</th>
                </tr>
              </thead>
              <tbody>
                @for (row of foreignRows(); track $index) {
                  <tr data-testid="foreign-key-row">
                    <td class="z-mono">{{ row.type }}</td>
                    <td class="z-mono">{{ row.fingerprint }}</td>
                    <td>{{ row.comment || '–' }}</td>
                  </tr>
                }
              </tbody>
            </table>
          </z-table-container>
        } @else if (keys.hasValue()) {
          <p class="body-sm z-muted">{{ K.fremdLeer }}</p>
        }
      </div>
    </z-panel>
  `,
})
export class AuthorizedKeysPanel {
  readonly serverId = input.required<string>();
  /** Unix user name. */
  readonly user = input.required<string>();
  /** True if keys may be added and removed (operator or admin). */
  readonly canEdit = input(false);
  /** Emitted when the user closes the panel. */
  readonly closed = output<void>();
  /** Emitted after the keys were changed, so the caller can reload counts. */
  readonly changed = output<void>();

  private readonly api = inject(AccountsApi);
  private readonly libraryApi = inject(SshKeysApi);
  private readonly clustersApi = inject(ClustersApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly stepUp = inject(StepUp);
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly T = TEXTE.accounts;
  protected readonly K = TEXTE.accounts.schluessel;
  protected readonly saving = signal(false);
  protected readonly selectedKey = signal('');

  protected readonly keys = resource({
    params: () => ({ serverId: this.serverId(), user: this.user() }),
    loader: ({ params, abortSignal }) =>
      this.api.listAuthorizedKeys(params.serverId, params.user, abortSignal),
  });

  protected readonly library = resource({
    params: () => (this.canEdit() ? { edit: true } : undefined),
    loader: ({ abortSignal }) => this.libraryApi.listKeys(false, abortSignal),
  });

  /** Cluster names for "über Cluster …"; failures fall back to the ids. */
  private readonly clusters = resource({
    params: () => ({ serverId: this.serverId() }),
    loader: ({ params, abortSignal }) =>
      this.clustersApi.listClusters(params.serverId, abortSignal),
  });

  protected readonly managedRows = computed(() =>
    this.keys.hasValue() ? toManagedKeyRows(this.keys.value()) : [],
  );
  protected readonly foreignRows = computed(() =>
    this.keys.hasValue() ? toForeignKeyRows(this.keys.value()) : [],
  );
  protected readonly addable = computed(() =>
    this.library.hasValue() ? addableKeys(this.library.value(), this.managedRows()) : [],
  );
  protected readonly loadError = computed(() => {
    const err = this.keys.error();
    return err ? accountsError(err) : undefined;
  });
  protected readonly libraryError = computed(() => !!this.library.error());

  protected readonly lastSynced = computed(() => {
    const at = this.keys.hasValue() ? toDate(this.keys.value().lastSyncedAt) : undefined;
    return at ? this.K.zuletzt(formatDateTime(at, this.locale)) : this.K.nieUebertragen;
  });

  protected clusterNames(ids: readonly string[]): string {
    const clusters = this.clusters.hasValue() ? this.clusters.value().clusters : [];
    return ids.map((id) => clusters.find((c) => c.id === id)?.name ?? id).join(', ');
  }

  protected reload(): void {
    if (!this.keys.isLoading()) {
      this.keys.reload();
    }
  }

  /** Adds the selected library key on server level. */
  async add(): Promise<void> {
    const keyId = this.selectedKey();
    if (!keyId) {
      return;
    }
    const saved = await this.save(withKey(serverLevelKeys(this.managedRows()), keyId));
    if (saved && this.selectedKey() === keyId) {
      this.selectedKey.set('');
    }
  }

  /** Removes a server-level key after a confirmation. */
  async remove(row: ManagedKeyRow): Promise<void> {
    const serverId = this.serverId();
    const user = this.user();
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: this.K.entfernenTitel(row.name),
        body: this.K.entfernenText,
        confirmLabel: this.K.entfernenBestaetigen,
        cancelLabel: this.K.entfernenAbbrechen,
        danger: true,
      }),
      { defaultValue: false },
    );
    if (confirmed && serverId === this.serverId() && user === this.user()) {
      await this.save(withoutKey(serverLevelKeys(this.managedRows()), row));
    }
  }

  /** Pushes the unchanged desired state again. */
  async resync(): Promise<void> {
    await this.save(serverLevelKeys(this.managedRows()));
  }

  private async save(next: ServerLevelKeys): Promise<boolean> {
    const serverId = this.serverId();
    const user = this.user();
    this.saving.set(true);
    try {
      const res = await this.stepUp.run(() =>
        this.api.setAuthorizedKeys(serverId, user, next.keyIds, next.inlineKeys),
      );
      if (serverId !== this.serverId() || user !== this.user()) {
        return false;
      }
      if (res.applied) {
        this.toast.success(this.K.gespeichert);
      } else {
        this.toast.warning(
          res.error ? `${this.K.gespeichertOffline} (${res.error})` : this.K.gespeichertOffline,
        );
      }
      this.keys.reload();
      this.changed.emit();
      return true;
    } catch (err) {
      if (!(err instanceof StepUpCanceledError) && serverId === this.serverId() && user === this.user()) {
        this.toast.error(accountsError(err).message, { title: this.K.speichernFehler });
      }
      return false;
    } finally {
      if (serverId === this.serverId() && user === this.user()) {
        this.saving.set(false);
      }
    }
  }
}
