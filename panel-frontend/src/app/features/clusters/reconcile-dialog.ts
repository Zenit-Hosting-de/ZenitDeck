import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, inject, signal } from '@angular/core';
import { FormField, apply, form, submit } from '@angular/forms/signals';
import { ZAlert, ZButton, ZCheckbox, ZDialogActions, ZDialogLayout } from 'zenit-ui';
import type { ConfigItem, Rollout } from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { apiError, type ApiErrorView } from '../rollouts/api-errors';
import {
  defaultStrategyModel,
  rolloutStrategySchema,
  toRolloutStrategy,
  type RolloutStrategyModel,
} from '../rollouts/rollout-strategy';
import { RolloutStrategyForm } from '../rollouts/rollout-strategy-form';
import { ROLLOUTS_SETTINGS } from '../rollouts/rollouts-settings';
import { ClustersApi } from './clusters-api';
import { kindLabel } from './config-kinds';
import { TEXTE } from '../../i18n/texte';

/** What the reconcile dialog needs. */
export interface ReconcileDialogData {
  readonly clusterId: string;
  readonly clusterName: string;
  readonly items: readonly ConfigItem[];
  /** Preselects "only drifted members" when the last report has drift. */
  readonly hasDrift: boolean;
}

/** Form model of {@link ReconcileDialog}. */
export interface ReconcileModel {
  onlyDrifted: boolean;
  includeMaintenance: boolean;
  strategy: RolloutStrategyModel;
}

/**
 * Dialog "Angleichen": which items, only members with drift, whether servers
 * in maintenance take part, and the rollout strategy (batch size, tolerated
 * failures, pause, health check). Starts the reconcile rollout and closes
 * with it, so the caller can open the rollout page.
 */
@Component({
  selector: 'app-reconcile-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    RolloutStrategyForm,
    ZAlert,
    ZButton,
    ZCheckbox,
    ZDialogActions,
    ZDialogLayout,
  ],
  template: `
    <z-dialog [title]="T.titel(data.clusterName)">
      <form id="reconcile-form" class="z-stack" novalidate (submit)="start($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="fehlerTitel">
            {{ e.message }}
            @if (e.detail) {
              <div class="mono-sm">{{ e.detail }}</div>
            }
          </z-alert>
        }
        <p class="body-sm">{{ T.text }}</p>
        <fieldset class="items">
          <legend class="title-sm">{{ T.elemente }}</legend>
          <z-checkbox [checked]="allItems()" (checkedChange)="setAll($event)">
            {{ T.alleElemente }}
          </z-checkbox>
          @if (!allItems()) {
            @for (item of data.items; track item.id) {
              <z-checkbox
                [checked]="selected().has(item.id)"
                (checkedChange)="toggle(item.id, $event)"
              >
                {{ item.name }} <span class="caption z-subtle">{{ kind(item.kind) }}</span>
              </z-checkbox>
            }
          }
          @if (itemsError()) {
            <span class="z-field__error" role="alert">{{ T.keineElemente }}</span>
          }
        </fieldset>
        <z-checkbox [formField]="reconcileForm.onlyDrifted">{{ T.nurAbweichende }}</z-checkbox>
        <z-checkbox [formField]="reconcileForm.includeMaintenance">
          {{ T.wartungEinbeziehen }}
        </z-checkbox>
        <app-rollout-strategy-form [field]="reconcileForm.strategy" />
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button zBtn="primary" type="submit" form="reconcile-form" [loading]="saving()">
          {{ T.starten }}
        </button>
      </ng-container>
    </z-dialog>
  `,
  styles: `
    .items {
      border: 0;
      margin: 0;
      padding: 0;
      min-inline-size: 0;
      display: grid;
      gap: var(--space-2);
    }
  `,
})
export class ReconcileDialog {
  protected readonly ref = inject<DialogRef<Rollout>>(DialogRef);
  protected readonly data = inject<ReconcileDialogData>(DIALOG_DATA);
  private readonly api = inject(ClustersApi);
  private readonly stepUp = inject(StepUp);
  private readonly strategy = inject(ROLLOUTS_SETTINGS).strategy;

  protected readonly T = TEXTE.cluster.angleichenDialog;
  protected readonly fehlerTitel = TEXTE.cluster.drift.aktionFehlerTitel;
  protected readonly kind = kindLabel;
  protected readonly saving = signal(false);
  protected readonly error = signal<ApiErrorView | undefined>(undefined);
  protected readonly allItems = signal(true);
  protected readonly selected = signal<ReadonlySet<string>>(new Set());
  protected readonly itemsError = signal(false);

  protected readonly model = signal<ReconcileModel>({
    onlyDrifted: this.data.hasDrift,
    includeMaintenance: false,
    strategy: defaultStrategyModel(this.strategy.defaults),
  });
  protected readonly reconcileForm = form(this.model, (p) => {
    apply(p.strategy, rolloutStrategySchema(this.strategy.limits));
  });

  protected setAll(checked: boolean): void {
    this.itemsError.set(false);
    this.allItems.set(checked);
  }

  protected toggle(id: string, checked: boolean): void {
    this.itemsError.set(false);
    this.selected.update((set) => {
      const next = new Set(set);
      if (checked) {
        next.add(id);
      } else {
        next.delete(id);
      }
      return next;
    });
  }

  protected start(event: Event): void {
    event.preventDefault();
    if (this.saving()) {
      return;
    }
    void submit(this.reconcileForm, async () => {
      const itemIds = this.allItems() ? [] : [...this.selected()];
      if (!this.allItems() && itemIds.length === 0) {
        this.itemsError.set(true);
        return;
      }
      const m = this.model();
      this.saving.set(true);
      this.error.set(undefined);
      try {
        const rollout = await this.stepUp.run(() =>
          this.api.reconcile({
            clusterId: this.data.clusterId,
            itemIds,
            serverIds: [],
            strategy: toRolloutStrategy(m.strategy),
            onlyDrifted: m.onlyDrifted,
            includeMaintenance: m.includeMaintenance,
          }),
        );
        this.ref.close(rollout);
      } catch (err) {
        if (!(err instanceof StepUpCanceledError)) {
          this.error.set(apiError(err));
        }
      } finally {
        this.saving.set(false);
      }
    });
  }
}
