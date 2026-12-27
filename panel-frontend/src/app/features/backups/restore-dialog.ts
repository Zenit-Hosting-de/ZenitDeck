import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import {
  ZAlert,
  ZButton,
  ZCheckbox,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
} from 'zenit-ui';
import type {
  BackupJob,
  BackupRun,
  BackupSnapshotInfo,
} from '../../../gen/zenitdeck/api/v1/backups_pb';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { BackupsApi, type RestoreInit } from './backups-api';
import { backupsError, type BackupsErrorView } from './backups-errors';
import { defaultRestorePath, isValidTargetPath, shortSnapshot } from './backups-model';
import { BACKUPS_SETTINGS } from './backups-settings';
import { TEXTE } from '../../i18n/texte';

/** Data of the restore dialog. */
export interface RestoreDialogData {
  readonly job: BackupJob;
  /** Server the snapshot belongs to (required for cluster jobs). */
  readonly serverId: string;
  readonly snapshot: BackupSnapshotInfo;
}

interface DbChoice {
  readonly label: string;
  selected: boolean;
  target: string;
  create: boolean;
}

/**
 * Dialog "Snapshot wiederherstellen": directory sources into a target
 * directory (new or empty unless "überschreiben"), database sources into a
 * named database (optionally created). Destructive: the job name must be
 * typed, and the panel asks for a fresh second factor (StepUp shows the
 * TOTP prompt and repeats the call once). Closes with the queued run.
 */
@Component({
  selector: 'app-backup-restore-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZAlert, ZButton, ZCheckbox, ZDialogActions, ZDialogLayout, ZField, ZInput],
  template: `
    <z-dialog [title]="R.titel(data.job.name)">
      <form id="backup-restore-form" class="z-stack" novalidate (submit)="start($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="R.fehler">
            {{ e.message }}
            @if (e.detail) {
              <span class="mono-sm">{{ e.detail }}</span>
            }
          </z-alert>
        }
        <p class="body-sm">{{ R.text }}</p>
        <p class="body-sm">
          {{ R.snapshot }}: <span class="mono-sm">{{ data.snapshot.id }}</span>
        </p>
        @if (dirLabels.length > 0) {
          <z-checkbox [(checked)]="restoreDirs">{{ R.verzeichnisse }}</z-checkbox>
          @if (restoreDirs()) {
            <z-field
              [label]="R.ziel"
              for="br-target"
              [hint]="R.zielHinweis"
              [error]="pathInvalid() ? R.pfadUngueltig : ''"
            >
              <input
                zInput
                mono
                id="br-target"
                autocomplete="off"
                [value]="targetPath()"
                (input)="targetPath.set(val($event))"
              />
            </z-field>
            @for (l of dirLabels; track l) {
              <z-checkbox [checked]="dirSelected().has(l)" (checkedChange)="toggleDir(l, $event)"
                ><span class="mono-sm">{{ l }}</span></z-checkbox
              >
            }
            <z-checkbox [(checked)]="overwrite">{{ R.ueberschreiben }}</z-checkbox>
            @if (overwrite()) {
              <z-alert status="warning" icon="warning">{{ R.ueberschreibenWarnung }}</z-alert>
            }
          }
        }
        @if (dbs().length > 0) {
          <h3 class="title-sm">{{ R.datenbanken }}</h3>
          <p class="caption z-subtle">{{ R.datenbankHinweis }}</p>
          @for (d of dbs(); track d.label) {
            <z-checkbox [checked]="d.selected" (checkedChange)="setDb(d, 'selected', $event)"
              ><span class="mono-sm">{{ d.label }}</span></z-checkbox
            >
            @if (d.selected) {
              <z-field
                [label]="R.datenbankZiel(d.label)"
                [for]="'br-db-' + d.label"
                [error]="dbInvalid(d) ? R.datenbankUngueltig : ''"
              >
                <input
                  zInput
                  mono
                  [id]="'br-db-' + d.label"
                  autocomplete="off"
                  [value]="d.target"
                  (input)="setDb(d, 'target', val($event))"
                />
              </z-field>
              <z-checkbox [checked]="d.create" (checkedChange)="setDb(d, 'create', $event)">{{
                R.datenbankAnlegen
              }}</z-checkbox>
            }
          }
        }
        @if (nothing()) {
          <z-alert status="info" icon="info">{{ R.nichtsGewaehlt }}</z-alert>
        }
        <z-field
          [label]="R.bestaetigung"
          for="br-confirm"
          [hint]="R.bestaetigungHinweis(data.job.name)"
          [error]="confirm() && !nameMatches() ? R.bestaetigungFalsch : ''"
        >
          <input
            zInput
            mono
            id="br-confirm"
            autocomplete="off"
            spellcheck="false"
            [placeholder]="data.job.name"
            [value]="confirm()"
            (input)="confirm.set(val($event))"
          />
        </z-field>
        <p class="caption z-subtle">{{ R.mfaHinweis }}</p>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button
          zBtn="danger"
          type="submit"
          form="backup-restore-form"
          [disabled]="!canStart()"
          [loading]="busy()"
        >
          {{ R.starten }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class RestoreDialog {
  protected readonly data = inject<RestoreDialogData>(DIALOG_DATA);
  protected readonly ref = inject<DialogRef<BackupRun>>(DialogRef);
  private readonly api = inject(BackupsApi);
  private readonly stepUp = inject(StepUp);
  private readonly settings = inject(BACKUPS_SETTINGS);
  protected readonly T = TEXTE.backups;
  protected readonly R = TEXTE.backups.restore;

  /** Directory and database labels of the job that are in the snapshot. */
  private readonly inSnapshot = (label: string) =>
    this.data.snapshot.sourceLabels.length === 0 || this.data.snapshot.sourceLabels.includes(label);
  protected readonly dirLabels = this.data.job.sources
    .filter((s) => s.source.case === 'directory' && this.inSnapshot(s.label))
    .map((s) => s.label);

  protected readonly restoreDirs = signal(this.dirLabels.length > 0);
  protected readonly targetPath = signal(
    defaultRestorePath(
      this.settings.restoreRoot,
      this.data.job.name,
      shortSnapshot(this.data.snapshot.id),
    ),
  );
  protected readonly dirSelected = signal(new Set(this.dirLabels));
  protected readonly overwrite = signal(false);
  protected readonly dbs = signal<DbChoice[]>(
    this.data.job.sources
      .filter((s) => s.source.case === 'database' && this.inSnapshot(s.label))
      .map((s) => ({
        label: s.label,
        selected: false,
        target: s.source.case === 'database' ? `${s.source.value.name}_restore` : '',
        create: true,
      })),
  );
  protected readonly confirm = signal('');
  protected readonly busy = signal(false);
  protected readonly error = signal<BackupsErrorView | undefined>(undefined);

  protected readonly nameMatches = computed(() => this.confirm() === this.data.job.name);
  protected readonly pathInvalid = computed(
    () => this.restoreDirs() && !isValidTargetPath(this.targetPath()),
  );
  protected readonly selectedDbs = computed(() => this.dbs().filter((d) => d.selected));
  protected readonly nothing = computed(
    () => !(this.restoreDirs() && this.dirSelected().size > 0) && this.selectedDbs().length === 0,
  );
  protected readonly canStart = computed(
    () =>
      this.nameMatches() &&
      !this.nothing() &&
      !this.pathInvalid() &&
      !this.selectedDbs().some((d) => this.dbInvalid(d)),
  );

  protected val(e: Event): string {
    return (e.target as HTMLInputElement).value;
  }

  protected dbInvalid(d: DbChoice): boolean {
    const re = new RegExp(
      d.create ? this.settings.dbIdentifierPattern : this.settings.dbNamePattern,
    );
    return !re.test(d.target);
  }

  protected toggleDir(label: string, on: boolean): void {
    this.dirSelected.update((s) => {
      const n = new Set(s);
      if (on) {
        n.add(label);
      } else {
        n.delete(label);
      }
      return n;
    });
  }

  protected setDb<K extends 'selected' | 'target' | 'create'>(
    d: DbChoice,
    key: K,
    value: DbChoice[K],
  ): void {
    d[key] = value;
    this.dbs.update((list) => [...list]);
  }

  /** The restore request of the form. */
  request(): RestoreInit {
    const dirs = this.restoreDirs() && this.dirSelected().size > 0;
    const all = this.dirSelected().size === this.dirLabels.length;
    return {
      serverId: this.data.serverId,
      snapshotId: this.data.snapshot.id,
      targetPath: dirs ? this.targetPath() : '',
      overwrite: dirs && this.overwrite(),
      sourceLabels: dirs && !all ? [...this.dirSelected()] : [],
      databases: this.selectedDbs().map((d) => ({
        sourceLabel: d.label,
        targetName: d.target,
        create: d.create,
      })),
    };
  }

  async start(event: Event): Promise<void> {
    event.preventDefault();
    if (!this.canStart()) {
      return;
    }
    this.busy.set(true);
    this.error.set(undefined);
    try {
      const run = await this.stepUp.run(() =>
        this.api.restore(this.data.job.id, this.confirm(), this.request()),
      );
      this.ref.close(run);
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.error.set(backupsError(err));
      }
    } finally {
      this.busy.set(false);
    }
  }
}
