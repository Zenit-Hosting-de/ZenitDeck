import { ChangeDetectionStrategy, Component, computed, inject, resource } from '@angular/core';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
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
import type { BackupTarget } from '../../../gen/zenitdeck/api/v1/backups_pb';
import { Session } from '../../core/auth/session';
import { BackupsApi } from './backups-api';
import { backupsError } from './backups-errors';
import { TargetDialog, type TargetDialogData } from './target-dialog';
import { TEXTE } from '../../i18n/texte';

/**
 * Sub-page "Speicherziele" (`/backups/ziele`): the S3 targets with
 * endpoint, bucket/prefix, access key hint (never the secret) and the
 * number of jobs using them. Admins create, edit and delete targets; a
 * target in use cannot be deleted.
 */
@Component({
  selector: 'app-backup-targets-page',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ZAlert,
    ZAlertAction,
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
      @if (targets.error(); as err) {
        <z-alert status="danger" icon="error" [title]="Z.ladeFehler">
          {{ errorText(err) }}
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="targets.reload()">
            {{ T.erneutLaden }}
          </button>
        </z-alert>
      }
      <z-panel [title]="Z.titel" headingLevel="2" flush [busy]="targets.isLoading()">
        @if (isAdmin()) {
          <button
            zPanelActions
            zBtn="primary"
            size="sm"
            type="button"
            (click)="edit()"
            data-testid="backup-target-create"
          >
            <z-icon name="add" />{{ Z.anlegen }}
          </button>
        }
        @if (!targets.hasValue() && targets.isLoading()) {
          <div class="z-stack"><z-skeleton width="70%" /><z-skeleton width="50%" /></div>
        } @else if (rows().length === 0 && targets.hasValue()) {
          <z-empty-state [title]="Z.leerTitel">{{ Z.leerText }}</z-empty-state>
        } @else if (rows().length > 0) {
          <z-table-container [ariaLabel]="Z.region">
            <table zTable>
              <thead>
                <tr>
                  <th>{{ Z.spalten.name }}</th>
                  <th>{{ Z.spalten.endpunkt }}</th>
                  <th>{{ Z.spalten.bucket }}</th>
                  <th>{{ Z.spalten.zugang }}</th>
                  <th>{{ Z.spalten.jobs }}</th>
                  @if (isAdmin()) {
                    <th>{{ Z.spalten.aktionen }}</th>
                  }
                </tr>
              </thead>
              <tbody>
                @for (t of rows(); track t.id) {
                  <tr data-testid="backup-target-row">
                    <td class="z-mono">{{ t.name }}</td>
                    <td class="z-mono">{{ t.endpoint }}</td>
                    <td class="z-mono">{{ t.bucket }}{{ t.prefix ? '/' + t.prefix : '' }}</td>
                    <td class="z-mono">{{ t.accessKeyHint }}</td>
                    <td>{{ Z.jobs(t.jobCount) }}</td>
                    @if (isAdmin()) {
                      <td>
                        <button
                          zBtn="ghost"
                          iconOnly
                          size="sm"
                          type="button"
                          [attr.aria-label]="Z.bearbeiten(t.name)"
                          (click)="edit(t)"
                        >
                          <z-icon name="edit" />
                        </button>
                        <button
                          zBtn="ghost"
                          iconOnly
                          size="sm"
                          type="button"
                          [disabled]="t.jobCount > 0"
                          [attr.aria-label]="Z.loeschen(t.name)"
                          (click)="remove(t)"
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
export class TargetsPage {
  private readonly api = inject(BackupsApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  protected readonly isAdmin = inject(Session).isAdmin;
  protected readonly T = TEXTE.backups;
  protected readonly Z = TEXTE.backups.ziele;
  protected readonly targets = resource({
    loader: ({ abortSignal }) => this.api.listTargets(abortSignal),
  });
  protected readonly rows = computed(() => (this.targets.hasValue() ? this.targets.value() : []));

  protected errorText(err: unknown): string {
    return backupsError(err).message;
  }

  async edit(target?: BackupTarget): Promise<void> {
    const ref = this.dialog.open<BackupTarget, TargetDialogData>(TargetDialog, {
      data: { target },
    });
    const saved = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (saved) {
      this.toast.success(this.T.gespeichert);
      this.targets.reload();
    }
  }

  async remove(t: BackupTarget): Promise<void> {
    const ok = await firstValueFrom(
      this.dialog.confirm({
        title: this.Z.loeschenTitel(t.name),
        body: this.Z.loeschenText,
        confirmLabel: this.Z.loeschenKnopf,
        cancelLabel: this.T.abbrechen,
        danger: true,
        requireText: t.name,
        requireLabel: this.Z.nameBestaetigen,
      }),
      { defaultValue: false },
    );
    if (!ok) {
      return;
    }
    try {
      await this.api.deleteTarget(t.id, t.name);
      this.toast.success(this.Z.geloescht(t.name));
      this.targets.reload();
    } catch (err) {
      const v = backupsError(err);
      this.toast.error(v.detail ? `${v.message} (${v.detail})` : v.message);
    }
  }
}
