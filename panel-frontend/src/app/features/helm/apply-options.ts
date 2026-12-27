import { ChangeDetectionStrategy, Component, computed, inject, input, model } from '@angular/core';
import { ZCheckbox, ZField, ZInput } from 'zenit-ui';
import type { ApplyOptions } from './helm-api';
import { HELM_SETTINGS, type HelmApplySettings } from './helm-settings';
import { parseTimeout } from './helm-view';
import { TEXTE } from '../../i18n/texte';

let nextId = 0;

/** Form state of {@link HelmApplyOptionsForm}. */
export interface ApplyOptionsModel {
  wait: boolean;
  atomic: boolean;
  /** Seconds as typed; '' = panel default. */
  timeout: string;
}

/** Initial form state from the settings. */
export function defaultApplyOptions(s: HelmApplySettings): ApplyOptionsModel {
  return {
    wait: s.defaultWait,
    atomic: s.defaultAtomic,
    timeout: s.defaultTimeoutSeconds > 0 ? String(s.defaultTimeoutSeconds) : '',
  };
}

/** Converts the form state; undefined when the timeout is invalid. */
export function toApplyOptions(m: ApplyOptionsModel, max: number): ApplyOptions | undefined {
  const timeoutSeconds = parseTimeout(m.timeout, max);
  if (Number.isNaN(timeoutSeconds)) {
    return undefined;
  }
  return { wait: m.wait || m.atomic, atomic: m.atomic, timeoutSeconds };
}

/** Options of install, upgrade and rollback: wait, atomic, timeout. */
@Component({
  selector: 'app-helm-apply-options',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZCheckbox, ZField, ZInput],
  template: `
    <fieldset class="z-stack">
      <legend class="title-sm">{{ T.optionen }}</legend>
      <z-checkbox
        [checked]="value().wait || value().atomic"
        [disabled]="value().atomic"
        (checkedChange)="patch({ wait: $event })"
        >{{ T.warten }}</z-checkbox
      >
      @if (allowAtomic()) {
        <z-checkbox
          [checked]="value().atomic"
          [ariaDescribedby]="id + '-atomic'"
          (checkedChange)="patch({ atomic: $event })"
          >{{ T.atomar }}</z-checkbox
        >
        <span class="caption z-subtle" [id]="id + '-atomic'">{{ T.atomarHinweis }}</span>
      }
      <z-field
        [label]="T.zeitlimit"
        [for]="id + '-timeout'"
        [hint]="T.zeitlimitHinweis(settings.timeoutMaxSeconds)"
        [error]="invalid() ? T.zeitlimitUngueltig(settings.timeoutMaxSeconds) : ''"
      >
        <input
          zInput
          mono
          inputmode="numeric"
          autocomplete="off"
          [id]="id + '-timeout'"
          [value]="value().timeout"
          (input)="patch({ timeout: $any($event.target).value })"
        />
      </z-field>
    </fieldset>
  `,
})
export class HelmApplyOptionsForm {
  readonly value = model.required<ApplyOptionsModel>();
  /** Offer --atomic (install and upgrade). */
  readonly allowAtomic = input(true);

  protected readonly settings = inject(HELM_SETTINGS).apply;
  protected readonly T = TEXTE.helm.installation;
  protected readonly id = `helm-apply-${nextId++}`;
  protected readonly invalid = computed(() =>
    Number.isNaN(parseTimeout(this.value().timeout, this.settings.timeoutMaxSeconds)),
  );

  protected patch(p: Partial<ApplyOptionsModel>): void {
    this.value.update((v) => ({ ...v, ...p }));
  }
}
