import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { FormField, applyEach, form, submit, validate } from '@angular/forms/signals';
import {
  ZAlert,
  ZBadge,
  ZButton,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZIcon,
  ZInput,
  ZSelect,
  ZToast,
} from 'zenit-ui';
import type { K8sNodeItem, K8sNodeTaintItem } from '../../../gen/zenitdeck/api/v1/k8snodes_pb';
import { fieldError } from '../../shared/forms';
import { K8sNodesApi } from './k8s-nodes-api';
import { K8S_NODES_SETTINGS } from './k8s-nodes-settings';
import { nodeError } from './node-errors';
import {
  formatTaint,
  splitTaints,
  taintKeyError,
  taintListError,
  taintValueError,
  type TaintRow,
} from './node-view';
import { TEXTE } from '../../i18n/texte';

/** Input of {@link TaintsDialog}. */
export interface TaintsDialogData {
  readonly clusterId: string;
  readonly nodeName: string;
  readonly taints: readonly K8sNodeTaintItem[];
}

/** Result: the updated node, or undefined when canceled. */
export type TaintsDialogResult = K8sNodeItem | undefined;

let nextId = 0;

/**
 * Dialog "Taints bearbeiten" of a node: key, value and effect per row. Taints
 * managed by Kubernetes (`protected`) are listed read-only and kept by the
 * panel. Saves the complete list of user taints (SetNodeTaints).
 */
@Component({
  selector: 'app-k8s-taints-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    ZAlert,
    ZBadge,
    ZButton,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZIcon,
    ZInput,
    ZSelect,
  ],
  template: `
    <z-dialog [title]="T.titel(data.nodeName)">
      <form id="k8s-taints-form" class="z-stack" novalidate (submit)="save($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="T.fehler">
            {{ e.message }}
            @if (e.detail) {
              <span class="mono-sm">{{ e.detail }}</span>
            }
          </z-alert>
        }
        <p class="body-sm z-muted">{{ T.hinweis }}</p>
        @if (protectedTaints.length > 0) {
          <div class="z-stack" data-testid="protected-taints">
            <span class="caption z-subtle">{{ T.geschuetzt }}</span>
            <div class="z-cluster">
              @for (t of protectedTaints; track $index) {
                <z-badge
                  ><span class="mono-sm">{{ format(t) }}</span></z-badge
                >
              }
            </div>
          </div>
        }
        @for (row of taintsForm.rows; track $index; let i = $index) {
          <div class="taint-row" data-testid="taint-row">
            <z-field
              [label]="T.schluessel"
              [for]="id + '-key-' + i"
              [error]="fieldError(row.key())"
            >
              <input
                zInput
                mono
                autocomplete="off"
                spellcheck="false"
                [id]="id + '-key-' + i"
                [formField]="row.key"
              />
            </z-field>
            <z-field [label]="T.wert" [for]="id + '-value-' + i" [error]="fieldError(row.value())">
              <input
                zInput
                mono
                autocomplete="off"
                spellcheck="false"
                [id]="id + '-value-' + i"
                [formField]="row.value"
              />
            </z-field>
            <z-field [label]="T.effekt" [for]="id + '-effect-' + i">
              <z-select>
                <select [id]="id + '-effect-' + i" [formField]="row.effect">
                  @for (e of effects; track e.value) {
                    <option [value]="e.value">{{ e.label }}</option>
                  }
                </select>
              </z-select>
            </z-field>
            <button
              zBtn="ghost"
              iconOnly
              type="button"
              class="taint-row__remove"
              [attr.aria-label]="T.entfernen(row.key().value())"
              (click)="remove(i)"
            >
              <z-icon name="close" />
            </button>
          </div>
        } @empty {
          <p class="z-muted body-sm">{{ T.keine }}</p>
        }
        @if (fieldError(taintsForm.rows()); as listError) {
          <span class="z-field__error" role="alert">{{ listError }}</span>
        }
        @if (hasNoExecute()) {
          <z-alert status="warning" icon="warning" [title]="T.noExecuteWarnung" />
        }
        <div class="z-cluster">
          <button zBtn="secondary" size="sm" type="button" (click)="add()">
            <z-icon name="add" />{{ T.hinzufuegen }}
          </button>
        </div>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="cancel()">{{ TN.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="k8s-taints-form" [loading]="busy()">
          {{ T.speichern }}
        </button>
      </ng-container>
    </z-dialog>
  `,
  styles: `
    .taint-row {
      display: grid;
      grid-template-columns: minmax(0, 1fr) minmax(0, 1fr) minmax(0, 1fr) auto;
      gap: var(--space-2);
      align-items: end;
    }
  `,
})
export class TaintsDialog {
  protected readonly data = inject<TaintsDialogData>(DIALOG_DATA);
  private readonly ref = inject<DialogRef<TaintsDialogResult>>(DialogRef);
  private readonly api = inject(K8sNodesApi);
  private readonly toast = inject(ZToast);
  private readonly settings = inject(K8S_NODES_SETTINGS);

  protected readonly T = TEXTE.k8sNodes.taintsDialog;
  protected readonly TN = TEXTE.k8sNodes;
  protected readonly fieldError = fieldError;
  protected readonly format = formatTaint;
  protected readonly id = `k8s-taint-${nextId++}`;
  protected readonly effects = this.settings.taints.effects.map((value) => ({
    value,
    label: TEXTE.k8sNodes.effekte[value] ?? value,
  }));

  private readonly split = splitTaints(this.data.taints);
  protected readonly protectedTaints = this.split.protectedTaints;
  protected readonly model = signal<{ rows: TaintRow[] }>({ rows: this.split.editable });

  protected readonly taintsForm = form(this.model, (p) => {
    const labels = this.settings.labels;
    const effects = this.settings.taints.effects;
    applyEach(p.rows, (row) => {
      validate(row.key, ({ value }) => {
        const message = taintKeyError(value(), labels);
        return message ? { kind: 'taintKey', message } : undefined;
      });
      validate(row.value, ({ value }) => {
        const message = taintValueError(value(), labels);
        return message ? { kind: 'taintValue', message } : undefined;
      });
      validate(row.effect, ({ value }) =>
        effects.includes(value()) ? undefined : { kind: 'effect', message: value() },
      );
    });
    validate(p.rows, ({ value }) => {
      const message = taintListError(value(), this.settings.taints);
      return message ? { kind: 'taintList', message } : undefined;
    });
  });

  protected readonly hasNoExecute = computed(() =>
    this.model().rows.some((r) => r.effect === 'NoExecute'),
  );
  protected readonly busy = signal(false);
  protected readonly error = signal<{ message: string; detail: string } | undefined>(undefined);

  protected add(): void {
    this.model.update((m) => ({
      rows: [
        ...m.rows,
        { key: '', value: '', effect: this.settings.taints.effects[0] ?? 'NoSchedule' },
      ],
    }));
  }

  protected remove(index: number): void {
    this.model.update((m) => ({ rows: m.rows.filter((_, i) => i !== index) }));
  }

  protected save(event: Event): void {
    event.preventDefault();
    void submit(this.taintsForm, async () => {
      this.busy.set(true);
      this.error.set(undefined);
      try {
        const node = await this.api.setTaints(
          this.data.clusterId,
          this.data.nodeName,
          this.model().rows.map((r) => ({
            key: r.key.trim(),
            value: r.value.trim(),
            effect: r.effect,
          })),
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
