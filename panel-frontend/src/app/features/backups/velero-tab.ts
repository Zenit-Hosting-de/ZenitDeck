import {
  ChangeDetectionStrategy,
  Component,
  computed,
  inject,
  input,
  resource,
} from '@angular/core';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialog,
  ZEmptyState,
  ZIcon,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZToast,
  type ZBadgeStatus,
} from 'zenit-ui';
import type { VeleroBackup, VeleroRestore } from '../../../gen/zenitdeck/api/v1/backups_pb';
import { Session } from '../../core/auth/session';
import { formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { BackupsApi } from './backups-api';
import { backupsError } from './backups-errors';
import { VeleroBackupDialog, VeleroRestoreDialog, type VeleroDialogData } from './velero-dialogs';
import { TEXTE } from '../../i18n/texte';

/** Badge of a Velero phase. */
export function veleroPhaseBadge(phase: string): ZBadgeStatus {
  switch (phase) {
    case 'Completed':
    case 'Enabled':
      return 'success';
    case 'PartiallyFailed':
      return 'warning';
    case 'Failed':
    case 'FailedValidation':
      return 'danger';
    case 'InProgress':
    case 'New':
      return 'info';
  }
  return 'neutral';
}

/**
 * Tab "Velero" of the Kubernetes cluster detail. Embed it in a
 * `z-tab-panel` of `cluster-detail` (wiring step):
 *
 * ```html
 * <z-tab-panel value="velero" [label]="TEXTE.backups.velero.titel">
 *   <app-velero-tab [clusterId]="id()" [readonly]="readonly" />
 * </z-tab-panel>
 * ```
 *
 * Shows whether Velero (velero.io/v1) is installed, its backups (phase,
 * namespaces, created, expiry, errors/warnings) and schedules. Operators
 * create backups; admins restore one (typed backup name + fresh second
 * factor). Every request runs as the acting user (impersonation), so
 * Kubernetes RBAC applies.
 */
@Component({
  selector: 'app-velero-tab',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyState,
    ZIcon,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZTable,
    ZTableContainer,
  ],
  template: `
    <div class="z-stack">
      @if (backups.error(); as err) {
        <z-alert status="danger" icon="error" [title]="V.ladeFehler">
          {{ errorText(err) }}
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="reload()">
            {{ T.erneutLaden }}
          </button>
        </z-alert>
      }
      @if (backups.hasValue() && !installed()) {
        <z-empty-state [title]="V.nichtInstalliert" data-testid="velero-not-installed" />
      } @else {
        <z-panel [title]="V.backups" headingLevel="3" flush [busy]="backups.isLoading()">
          <ng-container zPanelActions>
            @if (canCreate()) {
              <button
                zBtn="primary"
                size="sm"
                type="button"
                (click)="create()"
                data-testid="velero-create"
              >
                <z-icon name="add" />{{ V.anlegen }}
              </button>
            }
            <button
              zBtn="ghost"
              iconOnly
              size="sm"
              type="button"
              [attr.aria-label]="T.aktualisieren"
              (click)="reload()"
            >
              <z-icon name="refresh" />
            </button>
          </ng-container>
          @if (namespace()) {
            <p class="caption z-subtle">{{ namespace() }}</p>
          }
          @if (backups.isLoading() && !backups.hasValue()) {
            <div class="z-stack" [attr.aria-label]="V.laedt">
              <z-skeleton width="70%" /><z-skeleton width="50%" />
            </div>
          } @else if (backupRows().length === 0) {
            <z-empty-state [title]="V.leer" />
          } @else {
            <z-table-container [ariaLabel]="V.backupsRegion">
              <table zTable>
                <thead>
                  <tr>
                    <th>{{ V.spalten.name }}</th>
                    <th>{{ V.spalten.phase }}</th>
                    <th>{{ V.spalten.namespaces }}</th>
                    <th>{{ V.spalten.erstellt }}</th>
                    <th>{{ V.spalten.ablauf }}</th>
                    <th>{{ V.spalten.fehler }}</th>
                    @if (canRestore()) {
                      <th>{{ V.spalten.aktionen }}</th>
                    }
                  </tr>
                </thead>
                <tbody>
                  @for (row of backupRows(); track row.b.name) {
                    <tr data-testid="velero-backup-row">
                      <td class="z-mono">{{ row.b.name }}</td>
                      <td>
                        <z-badge [status]="row.badge" dot>{{ row.b.phase || T.unbekannt }}</z-badge>
                      </td>
                      <td class="mono-sm">{{ row.namespaces }}</td>
                      <td>{{ row.created }}</td>
                      <td>{{ row.expires }}</td>
                      <td>{{ row.b.errors }} / {{ row.b.warnings }}</td>
                      @if (canRestore()) {
                        <td>
                          <button
                            zBtn="secondary"
                            size="sm"
                            type="button"
                            [disabled]="
                              row.b.phase !== 'Completed' && row.b.phase !== 'PartiallyFailed'
                            "
                            [attr.aria-label]="V.wiederherstellen(row.b.name)"
                            (click)="restore(row.b)"
                          >
                            {{ TD.wiederherstellenKurz }}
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
        <z-panel [title]="V.zeitplaene" headingLevel="3" flush [busy]="schedules.isLoading()">
          @if (scheduleRows().length === 0) {
            <z-empty-state [title]="V.zeitplaeneLeer" />
          } @else {
            <z-table-container [ariaLabel]="V.zeitplaene">
              <table zTable>
                <thead>
                  <tr>
                    <th>{{ V.spalten.name }}</th>
                    <th>{{ V.spalten.zeitplan }}</th>
                    <th>{{ V.spalten.phase }}</th>
                    <th>{{ V.spalten.namespaces }}</th>
                    <th>{{ V.spalten.letztes }}</th>
                  </tr>
                </thead>
                <tbody>
                  @for (row of scheduleRows(); track row.s.name) {
                    <tr data-testid="velero-schedule-row">
                      <td class="z-mono">{{ row.s.name }}</td>
                      <td class="z-mono">{{ row.s.schedule }}</td>
                      <td>
                        @if (row.s.paused) {
                          <z-badge status="warning">{{ V.pausiert }}</z-badge>
                        } @else {
                          <z-badge [status]="row.badge" dot>{{
                            row.s.phase || T.unbekannt
                          }}</z-badge>
                        }
                      </td>
                      <td class="mono-sm">{{ row.namespaces }}</td>
                      <td>{{ row.last }}</td>
                    </tr>
                  }
                </tbody>
              </table>
            </z-table-container>
          }
        </z-panel>
      }
    </div>
  `,
})
export class VeleroTab {
  /** Id of the Kubernetes cluster. */
  readonly clusterId = input.required<string>();
  /** True when the cluster was imported read-only (no writes offered). */
  readonly readonly = input(false);

  private readonly api = inject(BackupsApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly session = inject(Session);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly T = TEXTE.backups;
  protected readonly V = TEXTE.backups.velero;
  protected readonly TD = TEXTE.backups.detail;

  protected readonly backups = resource({
    params: () => this.clusterId(),
    loader: ({ params, abortSignal }) => this.api.listVeleroBackups(params, abortSignal),
  });
  protected readonly schedules = resource({
    params: () => (this.installed() ? this.clusterId() : undefined),
    loader: ({ params, abortSignal }) => this.api.listVeleroSchedules(params, abortSignal),
  });
  protected readonly installed = computed(
    () => this.backups.hasValue() && this.backups.value().installed,
  );
  protected readonly namespace = computed(() =>
    this.backups.hasValue() ? this.V.namespace(this.backups.value().namespace) : '',
  );
  protected readonly canCreate = computed(() => this.session.canWrite() && !this.readonly());
  protected readonly canRestore = computed(() => this.session.isAdmin() && !this.readonly());

  private fmt(ts: Parameters<typeof toDate>[0]): string {
    const d = toDate(ts);
    return d ? formatDateTime(d, this.locale) : '';
  }

  protected readonly backupRows = computed(() =>
    (this.backups.hasValue() ? this.backups.value().backups : []).map((b) => ({
      b,
      badge: veleroPhaseBadge(b.phase),
      namespaces: b.includedNamespaces.length ? b.includedNamespaces.join(', ') : this.V.alle,
      created: this.fmt(b.createdAt),
      expires: this.fmt(b.expiresAt),
    })),
  );
  protected readonly scheduleRows = computed(() =>
    (this.schedules.hasValue() ? (this.schedules.value()?.schedules ?? []) : []).map((s) => ({
      s,
      badge: veleroPhaseBadge(s.phase),
      namespaces: s.includedNamespaces.length ? s.includedNamespaces.join(', ') : this.V.alle,
      last: this.fmt(s.lastBackupAt),
    })),
  );

  protected errorText(err: unknown): string {
    const v = backupsError(err);
    return v.detail ? `${v.message} (${v.detail})` : v.message;
  }

  protected reload(): void {
    this.backups.reload();
    this.schedules.reload();
  }

  async create(): Promise<void> {
    const ref = this.dialog.open<VeleroBackup, VeleroDialogData>(VeleroBackupDialog, {
      data: { clusterId: this.clusterId() },
    });
    const b = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (b) {
      this.toast.success(this.V.angelegt(b.name));
      this.backups.reload();
    }
  }

  async restore(b: VeleroBackup): Promise<void> {
    const ref = this.dialog.open<VeleroRestore, VeleroDialogData>(VeleroRestoreDialog, {
      data: { clusterId: this.clusterId(), backupName: b.name },
    });
    const r = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (r) {
      this.toast.success(this.V.restore.gestartet(r.name));
    }
  }
}
