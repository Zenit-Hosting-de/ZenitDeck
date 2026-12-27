import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  inject,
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
  ZIcon,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZToast,
} from 'zenit-ui';
import type { BackupJob, BackupRun } from '../../../gen/zenitdeck/api/v1/backups_pb';
import { Session } from '../../core/auth/session';
import { formatRelative, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { onVisibleInterval } from '../../core/visibility';
import { BackupsApi } from './backups-api';
import { backupsError } from './backups-errors';
import { isActive, runStatusView, scheduleText, scopeText } from './backups-model';
import { BACKUPS_SETTINGS } from './backups-settings';
import { JobEditorDialog, type JobEditorData } from './job-editor-dialog';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { TEXTE } from '../../i18n/texte';

/**
 * Sub-page "Jobs" (`/backups`): every backup job with scope (server or
 * logical cluster), target, schedule, next run and the status of the last
 * backup and restore test. Operators create, edit, delete (typed name) and
 * start jobs; the name opens the job detail (snapshots, restore).
 */
@Component({
  selector: 'app-backup-jobs-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RouterLink,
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
      @if (!canWrite()) {
        <z-alert status="neutral" icon="visibility">{{ T.nurLesen }}</z-alert>
      }
      @if (jobs.error(); as err) {
        <z-alert status="danger" icon="error" [title]="J.ladeFehler">
          {{ errorText(err) }}
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="jobs.reload()">
            {{ T.erneutLaden }}
          </button>
        </z-alert>
      }
      <z-panel [title]="J.titel" headingLevel="2" flush [busy]="jobs.isLoading()">
        <ng-container zPanelActions>
          @if (canWrite()) {
            <button
              zBtn="primary"
              size="sm"
              type="button"
              [disabled]="noTargets()"
              (click)="edit()"
              data-testid="backup-job-create"
            >
              <z-icon name="add" />{{ J.anlegen }}
            </button>
          }
          <button
            zBtn="ghost"
            iconOnly
            size="sm"
            type="button"
            [attr.aria-label]="T.aktualisieren"
            (click)="jobs.reload()"
          >
            <z-icon name="refresh" />
          </button>
        </ng-container>
        @if (canWrite() && noTargets()) {
          <z-alert status="info" icon="info">{{ J.keinZiel }}</z-alert>
        }
        @if (!jobs.hasValue() && jobs.isLoading()) {
          <div class="z-stack"><z-skeleton width="70%" /><z-skeleton width="50%" /></div>
        } @else if (jobs.hasValue() && rows().length === 0) {
          <z-empty-state [title]="J.leerTitel">{{ J.leerText }}</z-empty-state>
        } @else if (rows().length > 0) {
          <z-table-container [ariaLabel]="J.region">
            <table zTable>
              <thead>
                <tr>
                  <th>{{ J.spalten.name }}</th>
                  <th>{{ J.spalten.bereich }}</th>
                  <th>{{ J.spalten.ziel }}</th>
                  <th>{{ J.spalten.zeitplan }}</th>
                  <th>{{ J.spalten.naechster }}</th>
                  <th>{{ J.spalten.letzter }}</th>
                  <th>{{ J.spalten.test }}</th>
                  @if (canWrite()) {
                    <th>{{ J.spalten.aktionen }}</th>
                  }
                </tr>
              </thead>
              <tbody>
                @for (row of rows(); track row.job.id) {
                  <tr data-testid="backup-job-row">
                    <td>
                      <a
                        class="z-mono"
                        [routerLink]="['/backups/jobs', row.job.id]"
                        [attr.aria-label]="J.oeffnen(row.job.name)"
                        >{{ row.job.name }}</a
                      >
                      @if (!row.job.enabled) {
                        <z-badge status="neutral">{{ J.deaktiviert }}</z-badge>
                      }
                    </td>
                    <td>{{ row.scope }}</td>
                    <td class="z-mono">{{ row.job.targetName }}</td>
                    <td>{{ row.schedule }}</td>
                    <td>{{ row.next }}</td>
                    <td>
                      @if (row.last; as l) {
                        <z-badge [status]="l.badge" dot>{{ l.text }}</z-badge>
                        <span class="caption z-subtle">{{ row.lastWhen }}</span>
                      } @else {
                        {{ T.nie }}
                      }
                    </td>
                    <td>
                      @if (row.test; as t) {
                        <z-badge [status]="t.badge" dot>{{ t.text }}</z-badge>
                      } @else {
                        {{ T.nie }}
                      }
                    </td>
                    @if (canWrite()) {
                      <td>
                        <button
                          zBtn="ghost"
                          iconOnly
                          size="sm"
                          type="button"
                          [loading]="starting() === row.job.id"
                          [disabled]="row.active"
                          [attr.aria-label]="J.jetztSichern(row.job.name)"
                          (click)="run(row.job)"
                        >
                          <z-icon name="play_arrow" />
                        </button>
                        <button
                          zBtn="ghost"
                          iconOnly
                          size="sm"
                          type="button"
                          [attr.aria-label]="J.bearbeiten(row.job.name)"
                          (click)="edit(row.job)"
                        >
                          <z-icon name="edit" />
                        </button>
                        <button
                          zBtn="ghost"
                          iconOnly
                          size="sm"
                          type="button"
                          [attr.aria-label]="J.loeschen(row.job.name)"
                          (click)="remove(row.job)"
                        >
                          <z-icon name="delete" />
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
    </div>
  `,
})
export class JobsPage {
  private readonly api = inject(BackupsApi);
  private readonly dialog = inject(ZDialog);
  private readonly stepUp = inject(StepUp);
  private readonly toast = inject(ZToast);
  private readonly settings = inject(BACKUPS_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly canWrite = inject(Session).canWrite;
  protected readonly T = TEXTE.backups;
  protected readonly J = TEXTE.backups.jobs;
  protected readonly starting = signal<string | undefined>(undefined);

  protected readonly jobs = resource({
    loader: ({ abortSignal }) => this.api.listJobs({}, abortSignal),
  });
  private readonly targets = resource({
    loader: ({ abortSignal }) => this.api.listTargets(abortSignal),
  });
  protected readonly noTargets = computed(
    () => this.targets.hasValue() && this.targets.value().length === 0,
  );

  protected readonly rows = computed(() => {
    const now = new Date();
    const when = (ts: Parameters<typeof toDate>[0]) => {
      const d = toDate(ts);
      return d ? formatRelative(d, now, this.locale) : '';
    };
    const view = (r: BackupRun | undefined) => (r ? runStatusView(r.status) : undefined);
    return (this.jobs.hasValue() ? this.jobs.value() : []).map((job) => ({
      job,
      scope: scopeText(job),
      schedule: job.schedule
        ? scheduleText(job.schedule, this.settings.schedulePresets)
        : TEXTE.backups.zeitplan.manuell,
      next: job.enabled && job.nextRunAt ? when(job.nextRunAt) : TEXTE.backups.nie,
      last: view(job.lastRun),
      lastWhen: when(job.lastRun?.finishedAt ?? job.lastRun?.createdAt),
      test: view(job.lastRestoreTest),
      active: isActive(job.lastRun),
    }));
  });

  constructor() {
    onVisibleInterval(
      this.settings.listRefreshMs,
      () => {
        if (!this.jobs.isLoading()) {
          this.jobs.reload();
        }
      },
      { destroyRef: inject(DestroyRef) },
    );
  }

  protected errorText(err: unknown): string {
    return backupsError(err).message;
  }

  private showError(err: unknown): void {
    const v = backupsError(err);
    this.toast.error(v.detail ? `${v.message} (${v.detail})` : v.message);
  }

  async edit(job?: BackupJob): Promise<void> {
    const targets = this.targets.hasValue() ? this.targets.value() : await this.api.listTargets();
    const ref = this.dialog.open<BackupJob, JobEditorData>(JobEditorDialog, {
      data: { job, targets },
    });
    const saved = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (saved) {
      this.toast.success(this.T.gespeichert);
      this.jobs.reload();
      this.targets.reload();
    }
  }

  async run(job: BackupJob): Promise<void> {
    this.starting.set(job.id);
    try {
      const runs = await this.api.runJob(job.id);
      this.toast.success(this.J.gestartet(runs.length));
      this.jobs.reload();
    } catch (err) {
      this.showError(err);
    } finally {
      this.starting.set(undefined);
    }
  }

  async remove(job: BackupJob): Promise<void> {
    const ok = await firstValueFrom(
      this.dialog.confirm({
        title: this.J.loeschenTitel(job.name),
        body: this.J.loeschenText,
        confirmLabel: this.J.loeschenKnopf,
        cancelLabel: this.T.abbrechen,
        danger: true,
        requireText: job.name,
        requireLabel: TEXTE.backups.ziele.nameBestaetigen,
      }),
      { defaultValue: false },
    );
    if (!ok) {
      return;
    }
    try {
      await this.stepUp.run(() => this.api.deleteJob(job.id, job.name));
      this.toast.success(this.J.geloescht(job.name));
      this.jobs.reload();
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.showError(err);
      }
    }
  }
}
