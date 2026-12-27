import { ChangeDetectionStrategy, Component, computed, input, model, signal } from '@angular/core';
import { ZField, ZInput } from 'zenit-ui';
import { TEXTE } from '../../i18n/texte';

/** Errors of the confirmation fields ('' = fine). */
export interface ConfirmErrors {
  readonly name: string;
  readonly code: string;
}

/**
 * Checks the confirmation of a destructive plan (SECURITY.md 4.6): the typed
 * name must equal the cluster name, the code must look like a TOTP code and
 * must not be the code the panel just rejected.
 */
export function confirmErrors(
  name: string,
  code: string,
  clusterName: string,
  codePattern: RegExp,
  rejectedCode = '',
): ConfirmErrors {
  const B = TEXTE.k8sProvisioning.bestaetigung;
  const n = name.trim();
  const c = code.trim();
  return {
    name: n === '' ? B.nameFehlt : n !== clusterName ? B.nameFalsch : '',
    code:
      c === ''
        ? B.totpFehlt
        : !codePattern.test(c)
          ? B.totpFormat
          : rejectedCode !== '' && c === rejectedCode
            ? TEXTE.k8sProvisioning.fehler.totpFalsch
            : '',
  };
}

/** True if both fields are fine. */
export function confirmValid(e: ConfirmErrors): boolean {
  return e.name === '' && e.code === '';
}

let nextId = 0;

/**
 * Typed cluster name and fresh TOTP code for destructive plans (remove
 * nodes, restore). The parent owns the values (`name`, `code`, two-way) and
 * the errors (`confirmErrors`); errors show once a field was left or
 * `showErrors` is set.
 */
@Component({
  selector: 'app-k8s-confirm-fields',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZField, ZInput],
  template: `
    <z-field
      [label]="B.name"
      [for]="id + '-name'"
      [hint]="B.nameHinweis(clusterName())"
      [error]="nameError()"
    >
      <input
        zInput
        mono
        autocomplete="off"
        spellcheck="false"
        [id]="id + '-name'"
        [placeholder]="clusterName()"
        [disabled]="disabled()"
        [value]="name()"
        (input)="name.set(value($event))"
        (blur)="nameTouched.set(true)"
      />
    </z-field>
    <z-field [label]="B.totp" [for]="id + '-totp'" [hint]="B.totpHinweis" [error]="codeError()">
      <input
        zInput
        mono
        inputmode="numeric"
        autocomplete="one-time-code"
        spellcheck="false"
        [id]="id + '-totp'"
        [disabled]="disabled()"
        [value]="code()"
        (input)="code.set(value($event))"
        (blur)="codeTouched.set(true)"
      />
    </z-field>
  `,
  host: { class: 'z-stack' },
})
export class ConfirmFields {
  readonly clusterName = input.required<string>();
  readonly errors = input.required<ConfirmErrors>();
  readonly showErrors = input(false);
  readonly disabled = input(false);
  readonly name = model('');
  readonly code = model('');

  protected readonly B = TEXTE.k8sProvisioning.bestaetigung;
  protected readonly id = `k8s-confirm-${nextId++}`;
  protected readonly nameTouched = signal(false);
  protected readonly codeTouched = signal(false);

  protected readonly nameError = computed(() =>
    this.showErrors() || this.nameTouched() ? this.errors().name : '',
  );
  protected readonly codeError = computed(() =>
    this.showErrors() || this.codeTouched() ? this.errors().code : '',
  );

  protected value(event: Event): string {
    return (event.target as HTMLInputElement).value;
  }
}
