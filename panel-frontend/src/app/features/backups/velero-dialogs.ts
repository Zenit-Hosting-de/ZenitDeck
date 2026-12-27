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
import type { VeleroBackup, VeleroRestore } from '../../../gen/zenitdeck/api/v1/backups_pb';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { BackupsApi } from './backups-api';
import { backupsError, type BackupsErrorView } from './backups-errors';
import { commaList, parseMapping } from './backups-model';
import { BACKUPS_SETTINGS } from './backups-settings';
import { TEXTE } from '../../i18n/texte';

/** Data of the Velero dialogs. */
export interface VeleroDialogData {
  readonly clusterId: string;
  /** Restore: the backup to restore. */
  readonly backupName?: string;
}

/** Dialog "Velero-Backup erstellen" (operator). Closes with the backup. */
@Component({
  selector: 'app-velero-backup-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZAlert, ZButton, ZCheckbox, ZDialogActions, ZDialogLayout, ZField, ZInput],
  template: `
    <z-dialog [title]="V.titel">
      <form id="velero-backup-form" class="z-stack" novalidate (submit)="start($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="V.fehler"
            >{{ e.message }} <span class="mono-sm">{{ e.detail }}</span></z-alert
          >
        }
        @if (invalid()) {
          <z-alert status="warning" icon="warning">{{ V.ungueltig }}</z-alert>
        }
        <z-field [label]="V.name" for="vb-name" [hint]="V.nameHinweis">
          <input
            zInput
            mono
            id="vb-name"
            autocomplete="off"
            [value]="name()"
            (input)="name.set(val($event))"
          />
        </z-field>
        <z-field [label]="V.einschliessen" for="vb-inc">
          <input
            zInput
            mono
            id="vb-inc"
            autocomplete="off"
            [value]="include()"
            (input)="include.set(val($event))"
          />
        </z-field>
        <z-field [label]="V.ausschliessen" for="vb-exc">
          <input
            zInput
            mono
            id="vb-exc"
            autocomplete="off"
            [value]="exclude()"
            (input)="exclude.set(val($event))"
          />
        </z-field>
        <z-field [label]="V.ttl" for="vb-ttl">
          <input
            zInput
            mono
            id="vb-ttl"
            inputmode="numeric"
            [value]="ttl()"
            (input)="ttl.set(val($event))"
          />
        </z-field>
        <z-field [label]="V.speicherort" for="vb-loc">
          <input
            zInput
            mono
            id="vb-loc"
            autocomplete="off"
            [value]="location()"
            (input)="location.set(val($event))"
          />
        </z-field>
        <z-checkbox [(checked)]="volumes">{{ V.volumes }}</z-checkbox>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button
          zBtn="primary"
          type="submit"
          form="velero-backup-form"
          [disabled]="invalid()"
          [loading]="busy()"
        >
          {{ V.starten }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class VeleroBackupDialog {
  protected readonly data = inject<VeleroDialogData>(DIALOG_DATA);
  protected readonly ref = inject<DialogRef<VeleroBackup>>(DialogRef);
  private readonly api = inject(BackupsApi);
  private readonly settings = inject(BACKUPS_SETTINGS);
  protected readonly T = TEXTE.backups;
  protected readonly V = TEXTE.backups.velero.dialog;
  protected readonly name = signal('');
  protected readonly include = signal('');
  protected readonly exclude = signal('');
  protected readonly ttl = signal(String(this.settings.veleroDefaultTtlHours));
  protected readonly location = signal('');
  protected readonly volumes = signal(false);
  protected readonly busy = signal(false);
  protected readonly error = signal<BackupsErrorView | undefined>(undefined);
  protected readonly invalid = computed(() => {
    const nameRe = new RegExp(this.settings.veleroNamePattern);
    const nsRe = new RegExp(this.settings.veleroNamespacePattern);
    const ns = [
      ...commaList(this.include()).filter((n) => n !== '*'),
      ...commaList(this.exclude()),
    ];
    return (
      (this.name() !== '' && !nameRe.test(this.name())) ||
      (this.location() !== '' && !nameRe.test(this.location())) ||
      !/^\d{0,6}$/.test(this.ttl()) ||
      ns.some((n) => !nsRe.test(n))
    );
  });

  protected val(e: Event): string {
    return (e.target as HTMLInputElement).value;
  }

  async start(event: Event): Promise<void> {
    event.preventDefault();
    if (this.invalid()) {
      return;
    }
    this.busy.set(true);
    this.error.set(undefined);
    try {
      const b = await this.api.createVeleroBackup(this.data.clusterId, {
        name: this.name(),
        includedNamespaces: commaList(this.include()),
        excludedNamespaces: commaList(this.exclude()),
        ttlHours: Number(this.ttl() || 0),
        storageLocation: this.location(),
        snapshotVolumes: this.volumes(),
      });
      this.ref.close(b);
    } catch (err) {
      this.error.set(backupsError(err));
    } finally {
      this.busy.set(false);
    }
  }
}

/**
 * Dialog "Velero-Backup wiederherstellen" (admin): optional restore name,
 * namespaces and namespace mapping; the backup name must be typed and the
 * panel asks for a fresh second factor (StepUp).
 */
@Component({
  selector: 'app-velero-restore-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput],
  template: `
    <z-dialog [title]="R.titel(backup)">
      <form id="velero-restore-form" class="z-stack" novalidate (submit)="start($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="R.fehler"
            >{{ e.message }} <span class="mono-sm">{{ e.detail }}</span></z-alert
          >
        }
        <p class="body-sm">{{ R.text }}</p>
        @if (invalid()) {
          <z-alert status="warning" icon="warning">{{ R.ungueltig }}</z-alert>
        }
        <z-field [label]="R.name" for="vr-name">
          <input
            zInput
            mono
            id="vr-name"
            autocomplete="off"
            [value]="name()"
            (input)="name.set(val($event))"
          />
        </z-field>
        <z-field [label]="R.namespaces" for="vr-ns">
          <input
            zInput
            mono
            id="vr-ns"
            autocomplete="off"
            [value]="namespaces()"
            (input)="namespaces.set(val($event))"
          />
        </z-field>
        <z-field [label]="R.mapping" for="vr-map">
          <input
            zInput
            mono
            id="vr-map"
            autocomplete="off"
            [value]="mapping()"
            (input)="mapping.set(val($event))"
          />
        </z-field>
        <z-field [label]="R.bestaetigung" for="vr-confirm" [hint]="R.bestaetigungHinweis(backup)">
          <input
            zInput
            mono
            id="vr-confirm"
            autocomplete="off"
            spellcheck="false"
            [placeholder]="backup"
            [value]="confirm()"
            (input)="confirm.set(val($event))"
          />
        </z-field>
        <p class="caption z-subtle">{{ TR.mfaHinweis }}</p>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button
          zBtn="danger"
          type="submit"
          form="velero-restore-form"
          [disabled]="invalid() || confirm() !== backup"
          [loading]="busy()"
        >
          {{ R.starten }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class VeleroRestoreDialog {
  protected readonly data = inject<VeleroDialogData>(DIALOG_DATA);
  protected readonly ref = inject<DialogRef<VeleroRestore>>(DialogRef);
  private readonly api = inject(BackupsApi);
  private readonly stepUp = inject(StepUp);
  private readonly settings = inject(BACKUPS_SETTINGS);
  protected readonly T = TEXTE.backups;
  protected readonly R = TEXTE.backups.velero.restore;
  protected readonly TR = TEXTE.backups.restore;
  protected readonly backup = this.data.backupName ?? '';
  protected readonly name = signal('');
  protected readonly namespaces = signal('');
  protected readonly mapping = signal('');
  protected readonly confirm = signal('');
  protected readonly busy = signal(false);
  protected readonly error = signal<BackupsErrorView | undefined>(undefined);
  protected readonly invalid = computed(() => {
    const nameRe = new RegExp(this.settings.veleroNamePattern);
    const nsRe = new RegExp(this.settings.veleroNamespacePattern);
    const map = parseMapping(this.mapping());
    return (
      (this.name() !== '' && !nameRe.test(this.name())) ||
      commaList(this.namespaces()).some((n) => n !== '*' && !nsRe.test(n)) ||
      map === undefined ||
      Object.entries(map).some(([k, v]) => !nsRe.test(k) || !nsRe.test(v))
    );
  });

  protected val(e: Event): string {
    return (e.target as HTMLInputElement).value;
  }

  async start(event: Event): Promise<void> {
    event.preventDefault();
    if (this.invalid() || this.confirm() !== this.backup) {
      return;
    }
    this.busy.set(true);
    this.error.set(undefined);
    try {
      const r = await this.stepUp.run(() =>
        this.api.veleroRestore(this.data.clusterId, this.confirm(), {
          backupName: this.backup,
          restoreName: this.name(),
          includedNamespaces: commaList(this.namespaces()),
          namespaceMapping: parseMapping(this.mapping()) ?? {},
        }),
      );
      this.ref.close(r);
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.error.set(backupsError(err));
      }
    } finally {
      this.busy.set(false);
    }
  }
}
