import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, inject, signal } from '@angular/core';
import { FormField, form, submit, validate } from '@angular/forms/signals';
import {
  ZAlert,
  ZButton,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
  ZSelect,
} from 'zenit-ui';
import type { ClusterType, LogicalCluster } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { fieldError } from '../../shared/forms';
import { apiError, type ApiErrorView } from '../rollouts/api-errors';
import { typeLabel } from './cluster-rows';
import { ClustersApi } from './clusters-api';
import { CLUSTERS_SETTINGS } from './clusters-settings';
import { isClusterName } from './validation';
import { TEXTE } from '../../i18n/texte';

/** What the dialog edits: nothing for a new cluster. */
export interface ClusterDialogData {
  readonly cluster?: LogicalCluster;
  /** Registered types; the type is chosen only on creation. */
  readonly types: readonly ClusterType[];
}

/** Form model of {@link ClusterDialog}. */
export interface ClusterModel {
  name: string;
  type: string;
  description: string;
}

/**
 * Dialog "Cluster anlegen" / "Cluster bearbeiten": name, type (only on
 * creation) and description. Sends the request itself, so a rejected name
 * stays in the dialog; closes with the saved cluster.
 */
@Component({
  selector: 'app-cluster-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormField, ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput, ZSelect],
  template: `
    <z-dialog [title]="title">
      <form id="cluster-form" class="z-stack" novalidate (submit)="save($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="T.fehlerTitel">
            {{ e.message }}
            @if (e.detail) {
              <div class="mono-sm">{{ e.detail }}</div>
            }
          </z-alert>
        }
        <z-field
          [label]="T.name"
          for="cluster-name"
          [hint]="T.nameHinweis"
          [error]="fieldError(clusterForm.name())"
        >
          <input
            zInput
            mono
            id="cluster-name"
            autocomplete="off"
            spellcheck="false"
            [formField]="clusterForm.name"
          />
        </z-field>
        @if (!data.cluster) {
          <z-field [label]="T.typ" for="cluster-type">
            <z-select>
              <select id="cluster-type" [formField]="clusterForm.type">
                @for (t of typeOptions; track t.value) {
                  <option [value]="t.value">{{ t.label }}</option>
                }
              </select>
            </z-select>
          </z-field>
        }
        <z-field
          [label]="T.beschreibung"
          for="cluster-description"
          [hint]="T.beschreibungHinweis"
          [error]="fieldError(clusterForm.description())"
        >
          <textarea zInput id="cluster-description" [formField]="clusterForm.description"></textarea>
        </z-field>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="cluster-form" [loading]="saving()">
          {{ data.cluster ? T.speichern : T.anlegen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class ClusterDialog {
  protected readonly ref = inject<DialogRef<LogicalCluster>>(DialogRef);
  protected readonly data = inject<ClusterDialogData>(DIALOG_DATA);
  private readonly api = inject(ClustersApi);
  private readonly limits = inject(CLUSTERS_SETTINGS).limits;

  protected readonly T = TEXTE.cluster.dialog;
  protected readonly fieldError = fieldError;
  protected readonly title = this.data.cluster
    ? TEXTE.cluster.dialog.titelBearbeiten(this.data.cluster.name)
    : TEXTE.cluster.dialog.titelNeu;
  protected readonly typeOptions = (
    this.data.types.length > 0 ? this.data.types.map((t) => t.type) : ['generic']
  ).map((value) => ({ value, label: typeLabel(value) }));

  protected readonly saving = signal(false);
  protected readonly error = signal<ApiErrorView | undefined>(undefined);

  protected readonly model = signal<ClusterModel>({
    name: this.data.cluster?.name ?? '',
    type: this.data.cluster?.type || this.typeOptions[0]?.value || 'generic',
    description: this.data.cluster?.description ?? '',
  });

  protected readonly clusterForm = form(this.model, (p) => {
    validate(p.name, ({ value }) => {
      const v = value().trim();
      if (v === '') {
        return { kind: 'required', message: this.T.nameFehlt };
      }
      if (v.length > this.limits.nameMaxLength) {
        return { kind: 'maxLength', message: this.T.zuLang(this.limits.nameMaxLength) };
      }
      return isClusterName(v, this.limits.nameMaxLength)
        ? undefined
        : { kind: 'pattern', message: this.T.nameFormat };
    });
    validate(p.description, ({ value }) =>
      value().length > this.limits.descriptionMaxLength
        ? { kind: 'maxLength', message: this.T.zuLang(this.limits.descriptionMaxLength) }
        : undefined,
    );
  });

  protected save(event: Event): void {
    event.preventDefault();
    if (this.saving()) {
      return;
    }
    void submit(this.clusterForm, async () => {
      const m = this.model();
      this.saving.set(true);
      this.error.set(undefined);
      try {
        const cluster = this.data.cluster
          ? await this.api.updateCluster(this.data.cluster.id, {
              name: m.name.trim(),
              description: m.description.trim(),
              configJson: this.data.cluster.configJson,
            })
          : await this.api.createCluster({
              name: m.name.trim(),
              type: m.type,
              description: m.description.trim(),
            });
        this.ref.close(cluster);
      } catch (err) {
        this.error.set(apiError(err));
      } finally {
        this.saving.set(false);
      }
    });
  }
}
