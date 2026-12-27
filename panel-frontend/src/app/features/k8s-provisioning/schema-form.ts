import { NgTemplateOutlet } from '@angular/common';
import { ChangeDetectionStrategy, Component, input, model, signal } from '@angular/core';
import { ZCheckbox, ZField, ZInput, ZSelect } from 'zenit-ui';
import type { SchemaErrors, SchemaField, SchemaValues } from './config-schema';
import { TEXTE } from '../../i18n/texte';

let nextFormId = 0;

/**
 * Form generated from the configuration schema of a cluster type (see
 * `config-schema.ts`): select for enums, input for strings and integers,
 * textarea (one entry per line) for string lists, checkbox for booleans,
 * fieldsets for objects and a checkbox that switches an optional object
 * (S3 target) on. The values are a flat map keyed by the dotted path, bound
 * two-way through `values`; errors come from the caller
 * (`validateValues`), shown once `showErrors` is set or a field was left.
 */
@Component({
  selector: 'app-k8s-schema-form',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [NgTemplateOutlet, ZCheckbox, ZField, ZInput, ZSelect],
  template: `
    <div class="z-stack" data-testid="schema-form">
      <ng-container
        [ngTemplateOutlet]="fieldList"
        [ngTemplateOutletContext]="{ $implicit: fields() }"
      />
    </div>

    <ng-template #fieldList let-list>
      @for (f of asFields(list); track f.path) {
        @switch (f.kind) {
          @case ('group') {
            <fieldset class="z-stack k8s-group" [attr.data-testid]="'group-' + f.path">
              <legend class="title-sm">{{ f.label }}</legend>
              @if (f.optionalGroup) {
                <z-checkbox
                  [checked]="bool(f.path)"
                  [disabled]="disabled()"
                  (checkedChange)="set(f.path, $event)"
                  >{{ f.label }}</z-checkbox
                >
                @if (f.hint) {
                  <p class="body-sm z-muted">{{ f.hint }}</p>
                }
                @if (bool(f.path)) {
                  <ng-container
                    [ngTemplateOutlet]="fieldList"
                    [ngTemplateOutletContext]="{ $implicit: f.children }"
                  />
                }
              } @else {
                <ng-container
                  [ngTemplateOutlet]="fieldList"
                  [ngTemplateOutletContext]="{ $implicit: f.children }"
                />
              }
            </fieldset>
          }
          @case ('boolean') {
            <z-checkbox
              [checked]="bool(f.path)"
              [disabled]="disabled()"
              (checkedChange)="set(f.path, $event)"
              >{{ f.label }}</z-checkbox
            >
          }
          @case ('enum') {
            <z-field [label]="f.label" [for]="id(f)" [hint]="f.hint" [error]="error(f.path)">
              <z-select>
                <select
                  [id]="id(f)"
                  [disabled]="disabled()"
                  [value]="text(f.path)"
                  [attr.aria-invalid]="error(f.path) ? 'true' : null"
                  (change)="set(f.path, selectValue($event))"
                  (blur)="touch(f.path)"
                >
                  @if (!f.required) {
                    <option value="" [selected]="text(f.path) === ''">{{ T.standard }}</option>
                  }
                  @for (o of f.options; track o.value) {
                    <option [value]="o.value" [selected]="o.value === text(f.path)">
                      {{ o.label }}
                    </option>
                  }
                </select>
              </z-select>
            </z-field>
          }
          @case ('list') {
            <z-field [label]="f.label" [for]="id(f)" [hint]="f.hint" [error]="error(f.path)">
              <textarea
                zInput
                mono
                rows="3"
                spellcheck="false"
                autocomplete="off"
                [id]="id(f)"
                [disabled]="disabled()"
                [value]="text(f.path)"
                (input)="set(f.path, inputValue($event))"
                (blur)="touch(f.path)"
              ></textarea>
            </z-field>
          }
          @default {
            <z-field [label]="f.label" [for]="id(f)" [hint]="f.hint" [error]="error(f.path)">
              <input
                zInput
                mono
                spellcheck="false"
                autocomplete="off"
                [attr.inputmode]="f.kind === 'integer' ? 'numeric' : null"
                [attr.maxlength]="f.maxLength ?? null"
                [id]="id(f)"
                [disabled]="disabled()"
                [value]="text(f.path)"
                (input)="set(f.path, inputValue($event))"
                (blur)="touch(f.path)"
              />
            </z-field>
          }
        }
      }
    </ng-template>
  `,
  styles: `
    .k8s-group {
      border: 0;
      margin: 0;
      padding: 0;
    }
  `,
})
export class SchemaForm {
  /** Fields from `parseConfigSchema`. */
  readonly fields = input.required<readonly SchemaField[]>();
  /** Values keyed by path, two-way. */
  readonly values = model.required<SchemaValues>();
  /** Errors keyed by path (`validateValues`). */
  readonly errors = input<SchemaErrors>({});
  /** Shows every error, not only those of left fields (after "Weiter"). */
  readonly showErrors = input(false);
  readonly disabled = input(false);

  protected readonly T = TEXTE.k8sProvisioning.konfiguration;
  private readonly prefix = `k8s-cfg-${nextFormId++}`;
  private readonly touched = signal<ReadonlySet<string>>(new Set());

  protected asFields(list: unknown): readonly SchemaField[] {
    return list as readonly SchemaField[];
  }

  protected id(f: SchemaField): string {
    return `${this.prefix}-${f.path.replaceAll('.', '-')}`;
  }

  protected text(path: string): string {
    const v = this.values()[path];
    return typeof v === 'string' ? v : '';
  }

  protected bool(path: string): boolean {
    return this.values()[path] === true;
  }

  protected error(path: string): string {
    return this.showErrors() || this.touched().has(path) ? (this.errors()[path] ?? '') : '';
  }

  protected set(path: string, value: string | boolean): void {
    this.values.update((v) => ({ ...v, [path]: value }));
  }

  protected touch(path: string): void {
    if (!this.touched().has(path)) {
      this.touched.update((t) => new Set([...t, path]));
    }
  }

  protected inputValue(event: Event): string {
    return (event.target as HTMLInputElement | HTMLTextAreaElement).value;
  }

  protected selectValue(event: Event): string {
    return (event.target as HTMLSelectElement).value;
  }
}
