import { ChangeDetectionStrategy, Component, computed, inject, input, signal } from '@angular/core';
import { ZBadge, ZButton, ZIcon, ZTable, ZTableContainer } from 'zenit-ui';
import type { BackupRun } from '../../../gen/zenitdeck/api/v1/backups_pb';
import { formatBytes, formatDateTime, formatNumber, toDate } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { runKindText, runStatusView, shortSnapshot } from './backups-model';
import { TEXTE } from '../../i18n/texte';

/**
 * Table of backup runs (backups, restores, restore tests): start time, job,
 * server, kind, status, snapshot and size. A run with checks, warnings or
 * an error can be expanded to show them (restore test results: one line per
 * verified source).
 */
@Component({
  selector: 'app-backup-runs-table',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZBadge, ZButton, ZIcon, ZTable, ZTableContainer],
  template: `
    <z-table-container [ariaLabel]="V.region">
      <table zTable>
        <thead>
          <tr>
            <th>{{ V.spalten.zeit }}</th>
            @if (showJob()) {
              <th>{{ V.spalten.job }}</th>
            }
            <th>{{ V.spalten.server }}</th>
            <th>{{ V.spalten.art }}</th>
            <th>{{ V.spalten.status }}</th>
            <th>{{ V.spalten.snapshot }}</th>
            <th>{{ V.spalten.umfang }}</th>
            <th>{{ V.spalten.ausloeser }}</th>
            <th>{{ V.spalten.details }}</th>
          </tr>
        </thead>
        <tbody>
          @for (row of rows(); track row.run.id) {
            <tr data-testid="backup-run-row">
              <td>{{ row.when }}</td>
              @if (showJob()) {
                <td class="z-mono">{{ row.run.jobName }}</td>
              }
              <td>{{ row.run.serverName }}</td>
              <td>{{ row.kind }}</td>
              <td>
                <z-badge [status]="row.status.badge" dot>{{ row.status.text }}</z-badge>
              </td>
              <td class="z-mono" [attr.title]="row.run.snapshotId">{{ row.snapshot }}</td>
              <td>{{ row.size }}</td>
              <td>{{ row.trigger }}</td>
              <td>
                @if (row.hasDetails) {
                  <button
                    zBtn="ghost"
                    iconOnly
                    size="sm"
                    type="button"
                    [attr.aria-expanded]="open() === row.run.id"
                    [attr.aria-label]="V.detailsZeigen(row.snapshot || row.run.id.slice(0, 8))"
                    (click)="toggle(row.run.id)"
                  >
                    <z-icon [name]="open() === row.run.id ? 'expand_less' : 'expand_more'" />
                  </button>
                }
              </td>
            </tr>
            @if (open() === row.run.id) {
              <tr data-testid="backup-run-details">
                <td [attr.colspan]="showJob() ? 9 : 8">
                  @if (row.run.error) {
                    <p class="body-sm">
                      <strong>{{ V.fehler }}:</strong>
                      <span class="mono-sm">{{ row.run.error }}</span>
                    </p>
                  }
                  @if (row.run.checks.length > 0) {
                    <p class="body-sm">
                      <strong>{{ V.pruefungen }}</strong>
                    </p>
                    <ul>
                      @for (c of row.run.checks; track c.label) {
                        <li>
                          <z-badge [status]="c.ok ? 'success' : 'danger'" dot>{{
                            c.label
                          }}</z-badge>
                          <span class="mono-sm">{{ c.message }}</span>
                        </li>
                      }
                    </ul>
                  }
                  @if (row.run.warnings.length > 0) {
                    <p class="body-sm">
                      <strong>{{ V.warnungen }}</strong>
                    </p>
                    <ul>
                      @for (w of row.run.warnings; track $index) {
                        <li class="mono-sm">{{ w }}</li>
                      }
                    </ul>
                  }
                </td>
              </tr>
            }
          }
        </tbody>
      </table>
    </z-table-container>
  `,
})
export class RunsTable {
  /** Runs, newest first. */
  readonly runs = input.required<readonly BackupRun[]>();
  /** Show the job column (off on the job detail). */
  readonly showJob = input(true);

  private readonly locale = inject(APP_SETTINGS).locale;
  protected readonly V = TEXTE.backups.verlauf;
  protected readonly open = signal<string | undefined>(undefined);

  protected readonly rows = computed(() =>
    this.runs().map((run) => {
      const at = toDate(run.startedAt ?? run.createdAt);
      return {
        run,
        when: at ? formatDateTime(at, this.locale) : '',
        kind: runKindText(run.kind),
        status: runStatusView(run.status),
        snapshot: shortSnapshot(run.snapshotId),
        size:
          run.files || run.bytes
            ? this.V.umfang(
                formatNumber(Number(run.files), this.locale),
                formatBytes(run.bytes, this.locale),
              )
            : '',
        trigger: this.V.ausloeser[run.trigger] ?? run.trigger,
        hasDetails: run.error !== '' || run.checks.length > 0 || run.warnings.length > 0,
      };
    }),
  );

  protected toggle(id: string): void {
    this.open.update((cur) => (cur === id ? undefined : id));
  }
}
