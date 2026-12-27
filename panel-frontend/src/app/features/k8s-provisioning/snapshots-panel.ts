import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  inject,
  input,
  output,
  resource,
  signal,
} from '@angular/core';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZButton,
  ZDialog,
  ZEmptyAction,
  ZEmptyState,
  ZIcon,
  ZNum,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZToast,
} from 'zenit-ui';
import type { ProvRun } from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { CreateSnapshotDialog, type CreateSnapshotData } from './create-snapshot-dialog';
import { K8S_PROVISIONING_SETTINGS } from './k8s-provisioning-settings';
import { PlanConfirmDialog, type PlanConfirmData } from './plan-confirm-dialog';
import { toSnapshotRows, type SnapshotRow } from './plan-model';
import { ProvisioningApi } from './provisioning-api';
import { provisioningError } from './provisioning-errors';
import { TEXTE } from '../../i18n/texte';

/**
 * etcd snapshots of a provisioned cluster: list (manual, scheduled and
 * pre-upgrade snapshots, local or S3, newest first, with the time of the
 * last sync), "Snapshot erstellen" (operators) and "Wiederherstellen"
 * (admins): the restore is planned first (RestoreSnapshot plan_only) and
 * then confirmed with the typed cluster name and a fresh TOTP code.
 * Emits `runStarted` with every started run so the host can show its
 * progress.
 */
@Component({
  selector: 'app-k8s-snapshots-panel',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ZAlert,
    ZAlertAction,
    ZButton,
    ZEmptyAction,
    ZEmptyState,
    ZIcon,
    ZNum,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZTable,
    ZTableContainer,
  ],
  template: `
    <z-panel [title]="S.titel" headingLevel="3" flush data-testid="snapshots-panel">
      <ng-container zPanelActions>
        @if (syncedText()) {
          <span class="caption z-muted" data-testid="snapshots-synced">{{ syncedText() }}</span>
        }
        <button zBtn="ghost" size="sm" type="button" (click)="snapshots.reload()">
          <z-icon name="refresh" />{{ S.neuLaden }}
        </button>
        @if (canOperate()) {
          <button
            zBtn="secondary"
            size="sm"
            type="button"
            data-testid="snapshot-open"
            (click)="create()"
          >
            <z-icon name="backup" />{{ S.erstellen }}
          </button>
        }
      </ng-container>
      @if (snapshots.isLoading() && !snapshots.hasValue()) {
        <div class="z-stack">
          @for (r of skeletonRows; track r) {
            <z-skeleton />
          }
        </div>
      } @else if (snapshots.error(); as err) {
        <z-alert status="danger" icon="error" [title]="S.ladeFehler">
          {{ errorText(err) }}
          <button
            zAlertAction
            zBtn="secondary"
            size="sm"
            type="button"
            (click)="snapshots.reload()"
          >
            {{ S.erneutLaden }}
          </button>
        </z-alert>
      } @else if (rows().length === 0) {
        <z-empty-state [title]="S.leerTitel">
          {{ S.leerText }}
          @if (canOperate()) {
            <button zEmptyAction zBtn="secondary" type="button" (click)="create()">
              {{ S.erstellen }}
            </button>
          }
        </z-empty-state>
      } @else {
        <z-table-container [ariaLabel]="S.tabelle">
          <table zTable>
            <thead>
              <tr>
                <th>{{ S.spalteName }}</th>
                <th>{{ S.spalteArt }}</th>
                <th>{{ S.spalteSpeicher }}</th>
                <th zNum>{{ S.spalteGroesse }}</th>
                <th zNum>{{ S.spalteErstellt }}</th>
                <th>{{ S.spalteVon }}</th>
                @if (canRestore()) {
                  <th>
                    <span class="z-visually-hidden">{{ S.spalteAktionen }}</span>
                  </th>
                }
              </tr>
            </thead>
            <tbody>
              @for (s of rows(); track s.id) {
                <tr data-testid="snapshot-row">
                  <td>
                    <span class="z-mono" [title]="s.location">{{ s.name }}</span>
                  </td>
                  <td>{{ s.kindText }}</td>
                  <td>{{ s.storageText }}</td>
                  <td zNum>{{ s.sizeText }}</td>
                  <td zNum>
                    <time [attr.datetime]="s.createdIso">{{ s.createdText }}</time>
                  </td>
                  <td>{{ s.createdBy }}</td>
                  @if (canRestore()) {
                    <td>
                      <button
                        zBtn="ghost"
                        size="sm"
                        type="button"
                        [attr.aria-label]="S.wiederherstellenVon(s.name)"
                        [loading]="planning() === s.id"
                        (click)="restore(s)"
                      >
                        <z-icon name="settings_backup_restore" />{{ S.wiederherstellen }}
                      </button>
                    </td>
                  }
                </tr>
              }
            </tbody>
          </table>
        </z-table-container>
      }
    </z-panel>
  `,
})
export class SnapshotsPanel {
  readonly clusterId = input.required<string>();
  readonly clusterName = input.required<string>();
  /** Create snapshots (operator and admin). */
  readonly canOperate = input(false);
  /** Restore snapshots (admin). */
  readonly canRestore = input(false);
  /** Server id -> name for the restore plan. */
  readonly serverNames = input<ReadonlyMap<string, string>>(new Map());
  /** Emitted with every started snapshot or restore run. */
  readonly runStarted = output<ProvRun>();

  private readonly api = inject(ProvisioningApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly locale = inject(APP_SETTINGS).locale;
  private readonly settings = inject(K8S_PROVISIONING_SETTINGS);

  protected readonly S = TEXTE.k8sProvisioning.snapshots;
  protected readonly R = TEXTE.k8sProvisioning.wiederherstellen;
  protected readonly skeletonRows = [0, 1, 2];
  protected readonly planning = signal('');

  protected readonly snapshots = resource({
    params: () => ({ id: this.clusterId() }),
    loader: ({ params, abortSignal }) => this.api.listSnapshots(params.id, 0, abortSignal),
  });

  protected readonly rows = computed(() =>
    this.snapshots.hasValue() ? toSnapshotRows(this.snapshots.value().snapshots, this.locale) : [],
  );
  protected readonly syncedText = computed(() => {
    const at = this.snapshots.hasValue() ? toDate(this.snapshots.value().syncedAt) : undefined;
    return at ? this.S.synchronisiert(formatDateTime(at, this.locale)) : '';
  });

  constructor() {
    const ms = this.settings.snapshotRefreshMs;
    if (ms > 0) {
      const timer = setInterval(() => this.snapshots.reload(), ms);
      inject(DestroyRef).onDestroy(() => clearInterval(timer));
    }
  }

  /** Reloads the list (e.g. after a finished snapshot run). */
  reload(): void {
    this.snapshots.reload();
  }

  protected errorText(err: unknown): string {
    return provisioningError(err).message;
  }

  protected async create(): Promise<void> {
    const ref = this.dialog.open<ProvRun, CreateSnapshotData>(CreateSnapshotDialog, {
      data: { clusterId: this.clusterId(), clusterName: this.clusterName() },
    });
    const run = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (run) {
      this.toast.success(this.S.erstellt);
      this.runStarted.emit(run);
    }
  }

  protected async restore(row: SnapshotRow): Promise<void> {
    if (this.planning()) {
      return;
    }
    this.planning.set(row.id);
    let plan;
    try {
      plan = await this.api.planRestore(this.clusterId(), row.id);
    } catch (err) {
      const view = provisioningError(err);
      this.toast.error(view.detail || view.message, { title: view.message });
      return;
    } finally {
      this.planning.set('');
    }
    const clusterId = this.clusterId();
    const ref = this.dialog.open<ProvRun, PlanConfirmData>(PlanConfirmDialog, {
      data: {
        title: this.R.titel(row.name),
        plan,
        clusterName: this.clusterName(),
        serverNames: this.serverNames(),
        confirmLabel: this.R.bestaetigen,
        note: this.R.hinweis,
        confirm: (confirmName) =>
          this.api.restoreSnapshot(clusterId, row.id, plan.runId, confirmName),
      },
    });
    const run = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (run) {
      this.toast.success(this.R.gestartet);
      this.runStarted.emit(run);
    }
  }
}
