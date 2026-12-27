import { ChangeDetectionStrategy, Component, inject, input } from '@angular/core';
import { FormField, type FieldTree } from '@angular/forms/signals';
import { ZCheckbox, ZField, ZInput } from 'zenit-ui';
import { fieldError } from '../../shared/forms';
import type { RolloutStrategyModel } from './rollout-strategy';
import { ROLLOUTS_SETTINGS } from './rollouts-settings';
import { TEXTE } from '../../i18n/texte';

let nextFormId = 0;

/**
 * Reusable fields of a rollout strategy: servers per batch, tolerated
 * failures, pause between batches and the health check after each batch
 * (agent connected, active units, CPU limit, wait time).
 *
 * The caller owns model and schema: put a {@link RolloutStrategyModel} into
 * its form model, apply `rolloutStrategySchema(limits)` to that path and pass
 * the field here, e.g. `<app-rollout-strategy-form [field]="form.strategy" />`.
 * `toRolloutStrategy()` turns the value into the request message.
 */
@Component({
  selector: 'app-rollout-strategy-form',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormField, ZCheckbox, ZField, ZInput],
  template: `
    <fieldset class="z-stack">
      <legend class="title-sm">{{ T.legende }}</legend>
      <div class="z-cluster">
        <z-field
          [label]="T.batchGroesse"
          [for]="id + '-batch'"
          [hint]="T.batchGroesseHinweis(limits.batchSizeMax)"
          [error]="fieldError(field().batchSize())"
        >
          <input
            zInput
            mono
            inputmode="numeric"
            autocomplete="off"
            [id]="id + '-batch'"
            [formField]="field().batchSize"
          />
        </z-field>
        <z-field
          [label]="T.maxFehler"
          [for]="id + '-failures'"
          [hint]="T.maxFehlerHinweis"
          [error]="fieldError(field().maxFailures())"
        >
          <input
            zInput
            mono
            inputmode="numeric"
            autocomplete="off"
            [id]="id + '-failures'"
            [formField]="field().maxFailures"
          />
        </z-field>
        <z-field
          [label]="T.pause"
          [for]="id + '-pause'"
          [hint]="T.pauseHinweis(limits.pauseMaxSeconds)"
          [error]="fieldError(field().pauseBetweenSeconds())"
        >
          <input
            zInput
            mono
            inputmode="numeric"
            autocomplete="off"
            [id]="id + '-pause'"
            [formField]="field().pauseBetweenSeconds"
          />
        </z-field>
      </div>
      <fieldset class="z-stack">
        <legend class="title-sm">{{ T.gesundheit }}</legend>
        <z-checkbox [formField]="field().requireOnline">{{ T.online }}</z-checkbox>
        <z-field
          [label]="T.dienste"
          [for]="id + '-units'"
          [hint]="T.diensteHinweis"
          [error]="fieldError(field().unitsActive())"
        >
          <input
            zInput
            mono
            autocomplete="off"
            spellcheck="false"
            placeholder="nginx.service"
            [id]="id + '-units'"
            [formField]="field().unitsActive"
          />
        </z-field>
        <div class="z-cluster">
          <z-field
            [label]="T.maxCpu"
            [for]="id + '-cpu'"
            [hint]="T.maxCpuHinweis"
            [error]="fieldError(field().maxCpuPercent())"
          >
            <input
              zInput
              mono
              inputmode="decimal"
              autocomplete="off"
              [id]="id + '-cpu'"
              [formField]="field().maxCpuPercent"
            />
          </z-field>
          <z-field
            [label]="T.warten"
            [for]="id + '-wait'"
            [hint]="T.wartenHinweis(limits.waitMaxSeconds)"
            [error]="fieldError(field().waitSeconds())"
          >
            <input
              zInput
              mono
              inputmode="numeric"
              autocomplete="off"
              [id]="id + '-wait'"
              [formField]="field().waitSeconds"
            />
          </z-field>
        </div>
      </fieldset>
    </fieldset>
  `,
  styles: `
    fieldset {
      border: 0;
      margin: 0;
      padding: 0;
      min-inline-size: 0;
    }
  `,
})
export class RolloutStrategyForm {
  /** The strategy part of the caller's form. */
  readonly field = input.required<FieldTree<RolloutStrategyModel>>();

  protected readonly limits = inject(ROLLOUTS_SETTINGS).strategy.limits;
  protected readonly T = TEXTE.rollouts.strategie;
  protected readonly fieldError = fieldError;
  protected readonly id = `strategy-${nextFormId++}`;
}
