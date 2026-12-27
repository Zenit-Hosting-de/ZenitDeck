import {
  ChangeDetectionStrategy,
  Component,
  computed,
  inject,
  input,
  linkedSignal,
  resource,
  signal,
} from '@angular/core';
import { RouterLink } from '@angular/router';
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
} from 'zenit-ui';
import {
  BackupRunKind,
  type BackupRun,
  type BackupSnapshotInfo,
} from '../../../gen/zenitdeck/api/v1/backups_pb';
import { Session } from '../../core/auth/session';
import { formatBytes, formatDateTime, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { ClustersApi } from '../clusters/clusters-api';
import { BackupsApi } from './backups-api';
import { backupsError } from './backups-errors';
import {
  retentionText,
  runStatusView,
  scheduleText,
  scopeText,
  shortSnapshot,
} from './backups-model';
import { BACKUPS_SETTINGS } from './backups-settings';
import { RestoreDialog, type RestoreDialogData } from './restore-dialog';
import { RunsTable } from './runs-table';
import { TEXTE } from '../../i18n/texte';

/**
 * Job detail (`/backups/jobs/:id?server=`): sources, schedule and
 * retention, the snapshot browser of one server (asked live from its agent;
 * cluster jobs choose the member), "Wiederherstellen" per snapshot for
 * admins (RestoreDialog: typed job name + fresh second factor), restore
 * tests (start, results with per-source checks) and the job's runs.
 */
@Component({
  selector: 'app-backup-job-detail',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RouterLink,
    RunsTable,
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
  ],
  template: `
    <div class="z-stack">
      <a zBtn="ghost" size="sm" routerLink="/backups"
        ><z-icon name="arrow_back" />{{ D.zurueck }}</a
      >
      @if (jobs.error(); as err) {
        <z-alert status="danger" icon="error" [title]="D.ladeFehler">{{ errorText(err) }}</z-alert>
      }
      @if (job(); as j) {
        <z-panel [title]="j.name" headingLevel="2">
          <dl class="z-stack">
            <div>
              <dt class="caption z-subtle">{{ J.spalten.bereich }}</dt>
              <dd>{{ scope() }}</dd>
            </div>
            <div>
              <dt class="caption z-subtle">{{ J.spalten.ziel }}</dt>
              <dd class="z-mono">{{ j.targetName }}</dd>
            </div>
            <div>
              <dt class="caption z-subtle">{{ J.spalten.zeitplan }}</dt>
              <dd>{{ schedule() }} ({{ j.timezone }})</dd>
            </div>
            @if (retention()) {
              <div>
                <dt class="caption z-subtle">{{ E.aufbewahrung }}</dt>
                <dd>{{ retention() }}</dd>
              </div>
            }
            <div>
              <dt class="caption z-subtle">{{ D.quellen }}</dt>
              <dd>
                @for (s of j.sources; track s.label) {
                  <span class="mono-sm">{{ s.label }}</span>{{ $last ? '' : ', ' }}
                }
              </dd>
            </div>
            <div>
              <dt class="caption z-subtle">{{ D.letzterTest }}</dt>
              <dd>
                @if (lastTest(); as t) {
                  <z-badge [status]="t.badge" dot>{{ t.text }}</z-badge>
                } @else {
                  {{ D.keinTest }}
                }
              </dd>
            </div>
          </dl>
        </z-panel>

        @if (isCluster()) {
          <z-field [label]="D.server" for="bd-server">
            <z-select>
              <select id="bd-server" (change)="serverId.set($any($event.target).value)">
                <option value="">{{ D.serverWaehlen }}</option>
                @for (m of members(); track m.serverId) {
                  <option [value]="m.serverId" [selected]="m.serverId === serverId()">
                    {{ m.serverName }}
                  </option>
                }
              </select>
            </z-select>
          </z-field>
        }

        <z-panel [title]="D.snapshots" headingLevel="2" flush [busy]="snapshots.isLoading()">
          <ng-container zPanelActions>
            @if (canWrite()) {
              <button
                zBtn="secondary"
                size="sm"
                type="button"
                [disabled]="!serverReady()"
                [loading]="testing() === 'latest'"
                (click)="test('')"
              >
                <z-icon name="fact_check" />{{ D.testNeuester }}
              </button>
            }
            <button
              zBtn="ghost"
              iconOnly
              size="sm"
              type="button"
              [attr.aria-label]="T.aktualisieren"
              (click)="snapshots.reload()"
            >
              <z-icon name="refresh" />
            </button>
          </ng-container>
          @if (snapshots.error(); as err) {
            <z-alert status="danger" icon="error" [title]="D.snapshotsFehler">
              {{ errorText(err) }}
              <button
                zAlertAction
                zBtn="secondary"
                size="sm"
                type="button"
                (click)="snapshots.reload()"
              >
                {{ T.erneutLaden }}
              </button>
            </z-alert>
          }
          @if (snapshots.hasValue() && snapshots.value()?.truncated) {
            <z-alert status="warning" icon="warning">{{ D.snapshotsGekuerzt }}</z-alert>
          }
          @if (!serverReady()) {
            <z-empty-state [title]="D.serverWaehlen" />
          } @else if (snapshots.isLoading() && !snapshots.hasValue()) {
            <div class="z-stack" [attr.aria-label]="D.snapshotsLaedt">
              <z-skeleton width="70%" /><z-skeleton width="50%" />
            </div>
          } @else if (snapshotRows().length === 0 && !snapshots.error()) {
            <z-empty-state [title]="D.snapshotsLeer" />
          } @else if (snapshotRows().length > 0) {
            <z-table-container [ariaLabel]="D.snapshotsRegion">
              <table zTable>
                <thead>
                  <tr>
                    <th>{{ D.spalten.zeit }}</th>
                    <th>{{ D.spalten.id }}</th>
                    <th>{{ D.spalten.quellen }}</th>
                    <th>{{ D.spalten.umfang }}</th>
                    <th>{{ D.spalten.gespeichert }}</th>
                    @if (canWrite()) {
                      <th>{{ D.spalten.aktionen }}</th>
                    }
                  </tr>
                </thead>
                <tbody>
                  @for (row of snapshotRows(); track row.snap.id) {
                    <tr data-testid="backup-snapshot-row">
                      <td>{{ row.when }}</td>
                      <td class="z-mono" [attr.title]="row.snap.id">{{ row.short }}</td>
                      <td class="mono-sm">{{ row.snap.sourceLabels.join(', ') }}</td>
                      <td>{{ row.size }}</td>
                      <td>{{ row.stored }}</td>
                      @if (canWrite()) {
                        <td>
                          <button
                            zBtn="ghost"
                            size="sm"
                            type="button"
                            [loading]="testing() === row.snap.id"
                            [attr.aria-label]="D.testen(row.short)"
                            (click)="test(row.snap.id)"
                          >
                            {{ D.testenKurz }}
                          </button>
                          @if (isAdmin()) {
                            <button
                              zBtn="secondary"
                              size="sm"
                              type="button"
                              [attr.aria-label]="D.wiederherstellen(row.short)"
                              (click)="restore(row.snap)"
                            >
                              {{ D.wiederherstellenKurz }}
                            </button>
                          }
                        </td>
                      }
                    </tr>
                  }
                </tbody>
              </table>
            </z-table-container>
          }
        </z-panel>

        <z-panel [title]="D.tests" headingLevel="2" flush [busy]="runs.isLoading()">
          @if (tests().length === 0) {
            <z-empty-state [title]="D.testsLeer" />
          } @else {
            <app-backup-runs-table [runs]="tests()" [showJob]="false" />
          }
        </z-panel>
        <z-panel [title]="D.laeufe" headingLevel="2" flush [busy]="runs.isLoading()">
          @if (others().length === 0) {
            <z-empty-state [title]="V.leer" />
          } @else {
            <app-backup-runs-table [runs]="others()" [showJob]="false" />
          }
        </z-panel>
      } @else if (jobs.isLoading()) {
        <z-skeleton width="60%" />
      }
    </div>
  `,
})
export class JobDetailPage {
  /** Route parameter: job id. */
  readonly id = input.required<string>();
  /** Query parameter `server`: preselected server of a cluster job. */
  readonly server = input('');

  private readonly api = inject(BackupsApi);
  private readonly clustersApi = inject(ClustersApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly settings = inject(BACKUPS_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;
  private readonly session = inject(Session);
  protected readonly canWrite = this.session.canWrite;
  protected readonly isAdmin = this.session.isAdmin;
  protected readonly T = TEXTE.backups;
  protected readonly D = TEXTE.backups.detail;
  protected readonly J = TEXTE.backups.jobs;
  protected readonly E = TEXTE.backups.editor;
  protected readonly V = TEXTE.backups.verlauf;
  protected readonly testing = signal<string | undefined>(undefined);

  protected readonly jobs = resource({
    loader: ({ abortSignal }) => this.api.listJobs({}, abortSignal),
  });
  protected readonly job = computed(() =>
    this.jobs.hasValue() ? this.jobs.value().find((j) => j.id === this.id()) : undefined,
  );
  protected readonly isCluster = computed(() => !!this.job()?.clusterId);
  private readonly cluster = resource({
    params: () => this.job()?.clusterId || undefined,
    loader: ({ params, abortSignal }) => this.clustersApi.getCluster(params, abortSignal),
  });
  protected readonly members = computed(() => {
    const role = this.job()?.clusterRole ?? '';
    const list = this.cluster.hasValue() ? (this.cluster.value()?.members ?? []) : [];
    return list.filter((m) => role === '' || m.roles.includes(role));
  });
  /** Selected server: the job's server, or the chosen cluster member. */
  protected readonly serverId = linkedSignal(() => this.job()?.serverId || this.server());
  protected readonly serverReady = computed(() => this.serverId() !== '');

  protected readonly snapshots = resource({
    params: () =>
      this.job() && this.serverReady()
        ? { jobId: this.id(), serverId: this.serverId() }
        : undefined,
    loader: ({ params, abortSignal }) =>
      this.api.listSnapshots(
        params.jobId,
        params.serverId,
        this.settings.snapshotLimit,
        abortSignal,
      ),
  });
  protected readonly runs = resource({
    params: () => this.id(),
    loader: ({ params, abortSignal }) =>
      this.api.listRuns({ jobId: params, limit: this.settings.runsPageSize }, abortSignal),
  });

  protected readonly scope = computed(() => (this.job() ? scopeText(this.job()!) : ''));
  protected readonly schedule = computed(() =>
    this.job()?.schedule
      ? scheduleText(this.job()!.schedule, this.settings.schedulePresets)
      : TEXTE.backups.zeitplan.manuell,
  );
  protected readonly retention = computed(() => retentionText(this.job()?.retention));
  protected readonly lastTest = computed(() =>
    this.job()?.lastRestoreTest ? runStatusView(this.job()!.lastRestoreTest!.status) : undefined,
  );
  private readonly runList = computed<BackupRun[]>(() =>
    this.runs.hasValue() ? this.runs.value() : [],
  );
  protected readonly tests = computed(() =>
    this.runList().filter((r) => r.kind === BackupRunKind.RESTORE_TEST),
  );
  protected readonly others = computed(() =>
    this.runList().filter((r) => r.kind !== BackupRunKind.RESTORE_TEST),
  );
  protected readonly snapshotRows = computed(() =>
    (this.snapshots.hasValue() ? (this.snapshots.value()?.snapshots ?? []) : []).map((snap) => {
      const at = toDate(snap.time);
      return {
        snap,
        short: shortSnapshot(snap.id),
        when: at ? formatDateTime(at, this.locale) : '',
        size: snap.bytes ? formatBytes(snap.bytes, this.locale) : '',
        stored: snap.storedBytes ? formatBytes(snap.storedBytes, this.locale) : '',
      };
    }),
  );

  protected errorText(err: unknown): string {
    const v = backupsError(err);
    return v.detail ? `${v.message} (${v.detail})` : v.message;
  }

  async test(snapshotId: string): Promise<void> {
    this.testing.set(snapshotId || 'latest');
    try {
      await this.api.runRestoreTest(this.id(), this.serverId(), snapshotId);
      this.toast.success(this.J.testGestartet);
      this.runs.reload();
    } catch (err) {
      this.toast.error(this.errorText(err));
    } finally {
      this.testing.set(undefined);
    }
  }

  async restore(snapshot: BackupSnapshotInfo): Promise<void> {
    const job = this.job();
    if (!job) {
      return;
    }
    const ref = this.dialog.open<BackupRun, RestoreDialogData>(RestoreDialog, {
      data: { job, serverId: this.serverId(), snapshot },
    });
    const run = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (run) {
      this.toast.success(TEXTE.backups.restore.gestartet);
      this.runs.reload();
    }
  }
}
