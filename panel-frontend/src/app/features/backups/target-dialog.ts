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
import type { BackupTarget } from '../../../gen/zenitdeck/api/v1/backups_pb';
import { BackupsApi, type TargetInput } from './backups-api';
import { backupsError, type BackupsErrorView } from './backups-errors';
import { BACKUPS_SETTINGS } from './backups-settings';
import { TEXTE } from '../../i18n/texte';

/** Data of the dialog: the target to edit, undefined to create one. */
export interface TargetDialogData {
  readonly target?: BackupTarget;
}

/**
 * Dialog "Speicherziel anlegen/bearbeiten": endpoint, bucket, prefix,
 * region, path style and the S3 credentials. The secret is write-only: on
 * edit both credential fields stay empty and only the access key hint is
 * shown; empty fields keep the stored credentials. Closes with the saved
 * target.
 */
@Component({
  selector: 'app-backup-target-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZAlert, ZButton, ZCheckbox, ZDialogActions, ZDialogLayout, ZField, ZInput],
  template: `
    <z-dialog [title]="title">
      <form id="backup-target-form" class="z-stack" novalidate (submit)="save($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="D.fehler">
            {{ e.message }}
            @if (e.detail) {
              <span class="mono-sm">{{ e.detail }}</span>
            }
          </z-alert>
        }
        <z-field
          [label]="D.name"
          for="bt-name"
          [hint]="D.nameHinweis"
          [error]="show() && invalid().name ? D.ungueltig.name : ''"
        >
          <input
            zInput
            mono
            id="bt-name"
            autocomplete="off"
            [value]="name()"
            (input)="name.set(val($event))"
          />
        </z-field>
        <z-field
          [label]="D.endpunkt"
          for="bt-endpoint"
          [hint]="D.endpunktHinweis"
          [error]="show() && invalid().endpoint ? D.ungueltig.endpunkt : ''"
        >
          <input
            zInput
            mono
            id="bt-endpoint"
            autocomplete="off"
            inputmode="url"
            [value]="endpoint()"
            (input)="endpoint.set(val($event))"
          />
        </z-field>
        <z-field
          [label]="D.bucket"
          for="bt-bucket"
          [error]="show() && invalid().bucket ? D.ungueltig.bucket : ''"
        >
          <input
            zInput
            mono
            id="bt-bucket"
            autocomplete="off"
            [value]="bucket()"
            (input)="bucket.set(val($event))"
          />
        </z-field>
        <z-field
          [label]="D.praefix"
          for="bt-prefix"
          [hint]="D.praefixHinweis"
          [error]="show() && invalid().prefix ? D.ungueltig.praefix : ''"
        >
          <input
            zInput
            mono
            id="bt-prefix"
            autocomplete="off"
            [value]="prefix()"
            (input)="prefix.set(val($event))"
          />
        </z-field>
        <z-field
          [label]="D.region"
          for="bt-region"
          [error]="show() && invalid().region ? D.ungueltig.region : ''"
        >
          <input
            zInput
            mono
            id="bt-region"
            autocomplete="off"
            [value]="region()"
            (input)="region.set(val($event))"
          />
        </z-field>
        <z-checkbox [(checked)]="pathStyle">{{ D.pfadStil }}</z-checkbox>
        <z-field
          [label]="D.zugangsschluessel"
          for="bt-access"
          [error]="show() && invalid().creds ? D.beideNoetig : ''"
        >
          <input
            zInput
            mono
            id="bt-access"
            autocomplete="off"
            spellcheck="false"
            [value]="accessKeyId()"
            (input)="accessKeyId.set(val($event))"
          />
        </z-field>
        <z-field [label]="D.geheimschluessel" for="bt-secret" [hint]="secretHint">
          <input
            zInput
            mono
            id="bt-secret"
            type="password"
            autocomplete="new-password"
            [value]="secret()"
            (input)="secret.set(val($event))"
          />
        </z-field>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="backup-target-form" [loading]="busy()">
          {{ T.speichern }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class TargetDialog {
  protected readonly data = inject<TargetDialogData>(DIALOG_DATA, { optional: true }) ?? {};
  protected readonly ref = inject<DialogRef<BackupTarget>>(DialogRef);
  private readonly api = inject(BackupsApi);
  private readonly settings = inject(BACKUPS_SETTINGS);
  protected readonly T = TEXTE.backups;
  protected readonly D = TEXTE.backups.zielDialog;
  private readonly t = this.data.target;
  protected readonly title = this.t ? this.D.bearbeitenTitel(this.t.name) : this.D.neuTitel;
  protected readonly secretHint = this.t
    ? this.D.geheimHinweisBearbeiten(this.t.accessKeyHint)
    : this.D.geheimHinweisNeu;

  protected readonly name = signal(this.t?.name ?? '');
  protected readonly endpoint = signal(this.t?.endpoint ?? 'https://');
  protected readonly bucket = signal(this.t?.bucket ?? '');
  protected readonly prefix = signal(this.t?.prefix ?? '');
  protected readonly region = signal(this.t?.region ?? '');
  protected readonly pathStyle = signal(this.t?.pathStyle ?? false);
  protected readonly accessKeyId = signal('');
  protected readonly secret = signal('');
  protected readonly show = signal(false);
  protected readonly busy = signal(false);
  protected readonly error = signal<BackupsErrorView | undefined>(undefined);

  protected readonly invalid = computed(() => {
    const s = this.settings;
    const creds = this.accessKeyId() !== '' || this.secret() !== '';
    const bothCreds = this.accessKeyId() !== '' && this.secret() !== '';
    return {
      name: !new RegExp(s.namePattern).test(this.name()),
      endpoint: !new RegExp(s.endpointPattern).test(this.endpoint()),
      bucket: !new RegExp(s.bucketPattern).test(this.bucket()) || this.bucket().includes('..'),
      prefix:
        this.prefix() !== '' &&
        (!new RegExp(s.prefixPattern).test(this.prefix()) ||
          /(^|\/)\.\.?(\/|$)/.test(this.prefix())),
      region: this.region() !== '' && !new RegExp(s.regionPattern).test(this.region()),
      creds: this.t ? creds && !bothCreds : !bothCreds,
    };
  });

  protected val(e: Event): string {
    return (e.target as HTMLInputElement).value;
  }

  async save(event: Event): Promise<void> {
    event.preventDefault();
    this.show.set(true);
    if (Object.values(this.invalid()).some(Boolean)) {
      return;
    }
    const input: TargetInput = {
      name: this.name(),
      endpoint: this.endpoint().replace(/\/$/, ''),
      bucket: this.bucket(),
      prefix: this.prefix(),
      region: this.region(),
      pathStyle: this.pathStyle(),
      accessKeyId: this.accessKeyId(),
      secretAccessKey: this.secret(),
    };
    this.busy.set(true);
    this.error.set(undefined);
    try {
      const saved = this.t
        ? await this.api.updateTarget(this.t.id, this.t.version, input)
        : await this.api.createTarget(input);
      this.secret.set('');
      this.ref.close(saved);
    } catch (err) {
      this.error.set(backupsError(err));
    } finally {
      this.busy.set(false);
    }
  }
}
