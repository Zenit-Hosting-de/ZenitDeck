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
import { Router } from '@angular/router';
import {
  ZAlert,
  ZAlertAction,
  ZButton,
  ZEmptyState,
  ZIcon,
  ZPanel,
  ZPanelActions,
  ZSelect,
  ZSkeleton,
} from 'zenit-ui';
import { BackupRunKind, type BackupRun } from '../../../gen/zenitdeck/api/v1/backups_pb';
import { onVisibleInterval } from '../../core/visibility';
import { BackupsApi } from './backups-api';
import { backupsError } from './backups-errors';
import { BACKUPS_SETTINGS } from './backups-settings';
import { RunsTable } from './runs-table';
import { TEXTE } from '../../i18n/texte';

const KINDS: Record<string, BackupRunKind> = {
  backup: BackupRunKind.BACKUP,
  restore: BackupRunKind.RESTORE,
  restore_test: BackupRunKind.RESTORE_TEST,
};

/**
 * Sub-page "Verlauf" (`/backups/verlauf?job=&art=`): the history of all
 * backups, restores and restore tests, filterable by kind, newest first,
 * with "Ältere laden" (keyset paging by run id).
 */
@Component({
  selector: 'app-backup-runs-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    RunsTable,
    ZAlert,
    ZAlertAction,
    ZButton,
    ZEmptyState,
    ZIcon,
    ZPanel,
    ZPanelActions,
    ZSelect,
    ZSkeleton,
  ],
  template: `
    <div class="z-stack">
      @if (page.error(); as err) {
        <z-alert status="danger" icon="error" [title]="V.ladeFehler">
          {{ errorText(err) }}
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="reset()">
            {{ T.erneutLaden }}
          </button>
        </z-alert>
      }
      <z-panel [title]="V.titel" headingLevel="2" flush [busy]="page.isLoading()">
        <ng-container zPanelActions>
          <z-select size="sm">
            <select [attr.aria-label]="V.filter" (change)="setKind($any($event.target).value)">
              <option value="" [selected]="art() === ''">{{ V.alle }}</option>
              @for (k of kindKeys; track k) {
                <option [value]="k" [selected]="art() === k">{{ V.arten[k] }}</option>
              }
            </select>
          </z-select>
          <button
            zBtn="ghost"
            iconOnly
            size="sm"
            type="button"
            [attr.aria-label]="T.aktualisieren"
            (click)="reset()"
          >
            <z-icon name="refresh" />
          </button>
        </ng-container>
        @if (runs().length === 0 && page.isLoading()) {
          <div class="z-stack"><z-skeleton width="70%" /><z-skeleton width="50%" /></div>
        } @else if (runs().length === 0) {
          <z-empty-state [title]="V.leer" />
        } @else {
          <app-backup-runs-table [runs]="runs()" />
          @if (more()) {
            <button
              zBtn="secondary"
              size="sm"
              type="button"
              [loading]="page.isLoading()"
              (click)="loadMore()"
            >
              {{ V.mehr }}
            </button>
          }
        }
      </z-panel>
    </div>
  `,
})
export class RunsPage {
  /** Query parameter `job`: only runs of this job. */
  readonly job = input('');
  /** Query parameter `art`: backup, restore or restore_test. */
  readonly art = input('');

  private readonly api = inject(BackupsApi);
  private readonly router = inject(Router);
  private readonly settings = inject(BACKUPS_SETTINGS);
  protected readonly T = TEXTE.backups;
  protected readonly V = TEXTE.backups.verlauf;
  protected readonly kindKeys = Object.keys(KINDS);
  private readonly before = signal('');
  /** Runs loaded so far (reset when the filter changes). */
  protected readonly runs = linkedSignal<{ job: string; art: string }, BackupRun[]>({
    source: () => ({ job: this.job(), art: this.art() }),
    computation: () => [],
  });

  protected readonly page = resource({
    params: () => ({ jobId: this.job(), kind: KINDS[this.art()], beforeId: this.before() }),
    loader: async ({ params, abortSignal }) => {
      const list = await this.api.listRuns(
        { ...params, limit: this.settings.runsPageSize },
        abortSignal,
      );
      this.runs.update((cur) => (params.beforeId ? [...cur, ...list] : list));
      return list;
    },
  });
  protected readonly more = computed(
    () => this.page.hasValue() && this.page.value().length >= this.settings.runsPageSize,
  );

  constructor() {
    onVisibleInterval(
      this.settings.listRefreshMs,
      () => {
        if (!this.page.isLoading() && this.before() === '') {
          this.page.reload();
        }
      },
      { destroyRef: inject(DestroyRef) },
    );
  }

  protected errorText(err: unknown): string {
    return backupsError(err).message;
  }

  protected setKind(kind: string): void {
    this.before.set('');
    void this.router.navigate([], {
      queryParams: { art: kind || null },
      queryParamsHandling: 'merge',
    });
  }

  protected reset(): void {
    if (this.before() === '') {
      this.page.reload();
    } else {
      this.before.set('');
    }
  }

  protected loadMore(): void {
    const last = this.runs().at(-1);
    if (last) {
      this.before.set(last.id);
    }
  }
}
