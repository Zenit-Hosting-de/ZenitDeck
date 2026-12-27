import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, effect, inject, resource, signal, untracked } from '@angular/core';
import {
  ZAlert,
  ZAlertAction,
  ZButton,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
  ZSelect,
  ZSkeleton,
  ZSpecList,
} from 'zenit-ui';
import type { ProvPlan } from '../../../gen/zenitdeck/api/v1/provisioning_pb';
import { errorMessage } from '../../core/api/errors';
import { K8S_PROVISIONING_SETTINGS } from './k8s-provisioning-settings';
import { upgradeTargets } from './plan-model';
import { ProvisioningApi } from './provisioning-api';
import { provisioningError, type ProvisioningErrorView } from './provisioning-errors';
import {
  defaultStrategy,
  strategyErrors,
  strategyValid,
  toStrategyInput,
  type StrategyModel,
} from './strategy-model';
import { TEXTE } from '../../i18n/texte';

/** Input of {@link UpgradeDialog}. */
export interface UpgradeData {
  readonly clusterId: string;
  readonly clusterName: string;
  /** "k3s" or "rke2". */
  readonly distribution: string;
  readonly currentVersion: string;
}

/**
 * First half of the upgrade: target version (allowed versions of the
 * distribution newer than the current one, at most one minor ahead) and the
 * rollout strategy for the workers (per batch, tolerated failures, pause,
 * health wait). Plans with PlanUpgrade and closes with the plan; the caller
 * confirms it with the plan confirmation dialog.
 */
@Component({
  selector: 'app-k8s-upgrade-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ZAlert,
    ZAlertAction,
    ZButton,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZInput,
    ZSelect,
    ZSkeleton,
    ZSpecList,
  ],
  template: `
    <z-dialog [title]="U.titel(data.clusterName)">
      <form id="k8s-upgrade-form" class="z-stack" novalidate (submit)="plan($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="e.message" data-testid="upgrade-error">{{
            e.detail
          }}</z-alert>
        }
        <z-spec-list [items]="[{ term: U.aktuell, value: data.currentVersion, mono: true }]" />
        @if (distributions.isLoading() && !distributions.hasValue()) {
          <z-skeleton />
        } @else if (distributions.error(); as err) {
          <z-alert status="danger" icon="error" [title]="A.ladeFehler" data-testid="upgrade-error">
            {{ loadError(err) }}
            <button
              zAlertAction
              zBtn="secondary"
              size="sm"
              type="button"
              (click)="distributions.reload()"
            >
              {{ A.erneutLaden }}
            </button>
          </z-alert>
        } @else if (targets().length === 0) {
          <z-alert status="info" icon="info" [title]="U.keinZiel" data-testid="upgrade-no-target" />
        } @else {
          <z-field [label]="U.ziel" for="k8s-upgrade-target" [hint]="U.zielHinweis">
            <z-select>
              <select
                id="k8s-upgrade-target"
                [disabled]="busy()"
                (change)="target.set(selectValue($event))"
              >
                @for (v of targets(); track v) {
                  <option [value]="v" [selected]="v === target()">{{ v }}</option>
                }
              </select>
            </z-select>
          </z-field>
          <fieldset class="z-stack k8s-fieldset">
            <legend class="title-sm">{{ U.strategie }}</legend>
            <p class="body-sm z-muted">{{ U.strategieHinweis }}</p>
            @for (f of strategyFields; track f.key) {
              <z-field
                [label]="f.label"
                [for]="'k8s-upgrade-' + f.key"
                [hint]="f.hint"
                [error]="err(f.key)"
              >
                <input
                  zInput
                  mono
                  inputmode="numeric"
                  autocomplete="off"
                  [id]="'k8s-upgrade-' + f.key"
                  [disabled]="busy()"
                  [value]="model()[f.key]"
                  (input)="set(f.key, $event)"
                />
              </z-field>
            }
          </fieldset>
        }
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ U.abbrechen }}</button>
        <button
          zBtn="primary"
          type="submit"
          form="k8s-upgrade-form"
          data-testid="upgrade-plan"
          [disabled]="targets().length === 0"
          [loading]="busy()"
        >
          {{ U.planen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
  styles: `
    .k8s-fieldset {
      border: 0;
      margin: 0;
      padding: 0;
    }
  `,
})
export class UpgradeDialog {
  protected readonly ref = inject<DialogRef<ProvPlan>>(DialogRef);
  protected readonly data = inject<UpgradeData>(DIALOG_DATA);
  private readonly api = inject(ProvisioningApi);
  private readonly limits = inject(K8S_PROVISIONING_SETTINGS).upgrade;

  protected readonly U = TEXTE.k8sProvisioning.upgrade;
  protected readonly A = TEXTE.k8sProvisioning.assistent;
  protected readonly loadError = errorMessage;
  protected readonly strategyFields: readonly {
    key: keyof StrategyModel;
    label: string;
    hint: string;
  }[] = [
    { key: 'batchSize', label: this.U.batch, hint: this.U.batchHinweis(this.limits.batchSizeMax) },
    { key: 'maxFailures', label: this.U.maxFehler, hint: this.U.maxFehlerHinweis },
    {
      key: 'pauseBetweenSeconds',
      label: this.U.pause,
      hint: this.U.pauseHinweis(this.limits.pauseMaxSeconds),
    },
    {
      key: 'healthWaitSeconds',
      label: this.U.warten,
      hint: this.U.wartenHinweis(this.limits.healthWaitMaxSeconds),
    },
  ];

  protected readonly distributions = resource({
    loader: ({ abortSignal }) => this.api.getDistributions(abortSignal),
  });
  protected readonly targets = computed(() => {
    const d = this.distributions.hasValue()
      ? this.distributions.value().find((x) => x.name === this.data.distribution)
      : undefined;
    return upgradeTargets(d?.versions ?? [], this.data.currentVersion);
  });
  protected readonly target = signal('');
  protected readonly model = signal<StrategyModel>(defaultStrategy(this.limits));
  protected readonly errors = computed(() => strategyErrors(this.model(), this.limits));
  protected readonly submitted = signal(false);
  protected readonly busy = signal(false);
  protected readonly error = signal<ProvisioningErrorView | undefined>(undefined);

  constructor() {
    effect(() => {
      const first = this.targets()[0] ?? '';
      untracked(() => {
        if (!this.targets().includes(this.target())) {
          this.target.set(first);
        }
      });
    });
  }

  protected err(key: keyof StrategyModel): string {
    return this.submitted() ? this.errors()[key] : '';
  }

  protected set(key: keyof StrategyModel, event: Event): void {
    const value = (event.target as HTMLInputElement).value;
    this.model.update((m) => ({ ...m, [key]: value }));
  }

  protected selectValue(event: Event): string {
    return (event.target as HTMLSelectElement).value;
  }

  protected async plan(event: Event): Promise<void> {
    event.preventDefault();
    this.submitted.set(true);
    if (this.busy() || !this.target() || !strategyValid(this.errors())) {
      return;
    }
    this.busy.set(true);
    this.error.set(undefined);
    try {
      this.ref.close(
        await this.api.planUpgrade(
          this.data.clusterId,
          this.target(),
          toStrategyInput(this.model()),
        ),
      );
    } catch (err) {
      this.error.set(provisioningError(err));
    } finally {
      this.busy.set(false);
    }
  }
}
