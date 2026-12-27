import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, inject, signal } from '@angular/core';
import { ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZSelect } from 'zenit-ui';
import type { ProvRun } from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { ProvisioningApi } from './provisioning-api';
import { provisioningError, type ProvisioningErrorView } from './provisioning-errors';
import { TEXTE } from '../../i18n/texte';

/** Input of {@link CreateSnapshotDialog}. */
export interface CreateSnapshotData {
  readonly clusterId: string;
  readonly clusterName: string;
}

/** Storage targets offered for an on-demand snapshot. */
export const SNAPSHOT_STORAGES = ['local', 's3'] as const;

/**
 * Starts an on-demand etcd snapshot (CreateSnapshot plans and starts it in
 * one call) on the init server, stored locally or in the S3 target of the
 * cluster. Closes with the started run.
 */
@Component({
  selector: 'app-k8s-create-snapshot-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZSelect],
  template: `
    <z-dialog [title]="S.erstellenTitel(data.clusterName)">
      <form id="k8s-snapshot-form" class="z-stack" novalidate (submit)="create($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="e.message" data-testid="snapshot-error">{{
            e.detail
          }}</z-alert>
        }
        <z-field [label]="S.speicherort" for="k8s-snapshot-storage" [hint]="S.speicherortHinweis">
          <z-select>
            <select
              id="k8s-snapshot-storage"
              [disabled]="busy()"
              (change)="storage.set(selectValue($event))"
            >
              @for (s of storages; track s) {
                <option [value]="s" [selected]="s === storage()">{{ S.speicher[s] }}</option>
              }
            </select>
          </z-select>
        </z-field>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ S.abbrechen }}</button>
        <button
          zBtn="primary"
          type="submit"
          form="k8s-snapshot-form"
          data-testid="snapshot-create"
          [loading]="busy()"
        >
          {{ S.erstellen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class CreateSnapshotDialog {
  protected readonly ref = inject<DialogRef<ProvRun>>(DialogRef);
  protected readonly data = inject<CreateSnapshotData>(DIALOG_DATA);
  private readonly api = inject(ProvisioningApi);

  protected readonly S = TEXTE.k8sProvisioning.snapshots;
  protected readonly storages = SNAPSHOT_STORAGES;
  protected readonly storage = signal<string>('local');
  protected readonly busy = signal(false);
  protected readonly error = signal<ProvisioningErrorView | undefined>(undefined);

  protected selectValue(event: Event): string {
    return (event.target as HTMLSelectElement).value;
  }

  protected async create(event: Event): Promise<void> {
    event.preventDefault();
    if (this.busy()) {
      return;
    }
    this.busy.set(true);
    this.error.set(undefined);
    try {
      this.ref.close(await this.api.createSnapshot(this.data.clusterId, this.storage()));
    } catch (err) {
      this.error.set(provisioningError(err));
    } finally {
      this.busy.set(false);
    }
  }
}
