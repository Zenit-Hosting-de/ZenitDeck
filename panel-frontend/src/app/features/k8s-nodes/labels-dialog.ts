import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, inject, signal } from '@angular/core';
import { applyEach, form, required, submit, validate } from '@angular/forms/signals';
import { ZAlert, ZBadge, ZButton, ZDialogActions, ZDialogLayout, ZToast } from 'zenit-ui';
import type { K8sNodeItem } from '../../../gen/zenitdeck/api/v1/k8snodes_pb';
import { LabelEditor } from '../../shared/label-editor/label-editor';
import type { LabelRow } from '../../shared/label-editor/labels';
import { TEXTE } from '../../i18n/texte';
import { K8sNodesApi } from './k8s-nodes-api';
import { K8S_NODES_SETTINGS } from './k8s-nodes-settings';
import { nodeError } from './node-errors';
import {
  isEmptyLabelChange,
  labelChange,
  labelKeyError,
  labelListError,
  labelValueError,
  splitLabels,
} from './node-view';

/** Input of {@link LabelsDialog}. */
export interface LabelsDialogData {
  readonly clusterId: string;
  readonly nodeName: string;
  readonly labels: Readonly<Record<string, string>>;
}

/** Result: the updated node, or undefined when nothing changed. */
export type LabelsDialogResult = K8sNodeItem | undefined;

/**
 * Dialog "Labels bearbeiten" of a node: the labels Kubernetes manages are
 * listed read-only, the others are edited with `app-label-editor`. Keys and
 * values are checked with the Kubernetes syntax from the settings; the
 * panel validates again. Saves only the difference (SetNodeLabels set/remove).
 */
@Component({
  selector: 'app-k8s-labels-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [LabelEditor, ZAlert, ZBadge, ZButton, ZDialogActions, ZDialogLayout],
  template: `
    <z-dialog [title]="T.titel(data.nodeName)">
      <form id="k8s-labels-form" class="z-stack" novalidate (submit)="save($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="T.fehler">
            {{ e.message }}
            @if (e.detail) {
              <span class="mono-sm">{{ e.detail }}</span>
            }
          </z-alert>
        }
        <p class="body-sm z-muted">{{ T.hinweis }}</p>
        @if (protectedLabels.length > 0) {
          <div class="z-stack" data-testid="protected-labels">
            <span class="title-sm">{{ T.geschuetzt }}</span>
            <div class="z-cluster">
              @for (l of protectedLabels; track l.key) {
                <z-badge
                  ><span class="mono-sm">{{ l.key }}={{ l.value }}</span></z-badge
                >
              }
            </div>
          </div>
        }
        <app-label-editor [rows]="labelsForm.rows" />
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="cancel()">{{ TN.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="k8s-labels-form" [loading]="busy()">
          {{ T.speichern }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class LabelsDialog {
  protected readonly data = inject<LabelsDialogData>(DIALOG_DATA);
  private readonly ref = inject<DialogRef<LabelsDialogResult>>(DialogRef);
  private readonly api = inject(K8sNodesApi);
  private readonly toast = inject(ZToast);
  private readonly settings = inject(K8S_NODES_SETTINGS).labels;

  protected readonly T = TEXTE.k8sNodes.labelsDialog;
  protected readonly TN = TEXTE.k8sNodes;

  private readonly split = splitLabels(this.data.labels, this.settings);
  protected readonly protectedLabels = this.split.protectedLabels;
  protected readonly model = signal<{ rows: LabelRow[] }>({
    rows: this.split.editable.map((r) => ({ ...r })),
  });

  protected readonly labelsForm = form(this.model, (p) => {
    applyEach(p.rows, (row) => {
      required(row.key, { message: TEXTE.labels.schluesselFehlt });
      validate(row.key, ({ value }) => {
        const message = labelKeyError(value(), this.settings);
        return message ? { kind: 'labelKey', message } : undefined;
      });
      validate(row.value, ({ value }) => {
        const message = labelValueError(value(), this.settings);
        return message ? { kind: 'labelValue', message } : undefined;
      });
    });
    validate(p.rows, ({ value }) => {
      const message = labelListError(value(), this.settings);
      return message ? { kind: 'labelList', message } : undefined;
    });
  });

  protected readonly busy = signal(false);
  protected readonly error = signal<{ message: string; detail: string } | undefined>(undefined);

  protected save(event: Event): void {
    event.preventDefault();
    void submit(this.labelsForm, async () => {
      const change = labelChange(this.split.editable, this.model().rows, this.settings);
      if (isEmptyLabelChange(change)) {
        this.toast.info(this.T.unveraendert);
        this.ref.close(undefined);
        return;
      }
      this.busy.set(true);
      this.error.set(undefined);
      try {
        const node = await this.api.setLabels(
          this.data.clusterId,
          this.data.nodeName,
          change.set,
          change.remove,
        );
        this.toast.success(this.T.gespeichert(this.data.nodeName));
        this.ref.close(node);
      } catch (err) {
        this.error.set(nodeError(err));
      } finally {
        this.busy.set(false);
      }
    });
  }

  protected cancel(): void {
    this.ref.close(undefined);
  }
}
