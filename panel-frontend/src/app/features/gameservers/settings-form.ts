import { ChangeDetectionStrategy, Component, computed, input, output } from '@angular/core';
import { ZButton, ZCheckbox, ZField, ZIcon, ZInput, ZSelect } from 'zenit-ui';
import {
  GameserverSettingType,
  type GameserverSettingSchema,
  type GameserverTemplate,
} from '../../../gen/zenitdeck/api/v1/gameservers_pb';
import { TEXTE } from '../../i18n/texte';

/** One rendered field of the form. */
interface FieldView {
  readonly s: GameserverSettingSchema;
  readonly id: string;
  readonly kind: 'bool' | 'enum' | 'text';
  readonly mono: boolean;
  readonly inputType: 'text' | 'password';
  readonly readonly: boolean;
  readonly hint: string;
  readonly reset: boolean;
}

/**
 * The settings of a game template as a form: one field per setting of the
 * template (schema from the panel), booleans as checkbox, enums as select,
 * secrets as password field. `mode = 'edit'` locks immutable settings and
 * offers "Auf Standard zurücksetzen" per setting. The values stay with the
 * caller (`values` in, `valueChange` out); validation messages come in as
 * `errors` (see `validateSettings`).
 */
@Component({
  selector: 'app-gameserver-settings-form',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZButton, ZCheckbox, ZField, ZIcon, ZInput, ZSelect],
  template: `
    <div class="z-stack" data-testid="settings-form">
      @for (f of fields(); track f.s.key) {
        @switch (f.kind) {
          @case ('bool') {
            <z-checkbox
              [checked]="value(f.s.key) === 'true'"
              [disabled]="f.readonly || f.reset"
              (checkedChange)="set(f.s.key, $event ? 'true' : 'false')"
              >{{ f.s.label }}</z-checkbox
            >
          }
          @case ('enum') {
            <z-field
              [label]="f.s.label"
              [for]="f.id"
              [hint]="f.hint"
              [error]="errors()[f.s.key] ?? ''"
            >
              <z-select>
                <select
                  [id]="f.id"
                  [disabled]="f.readonly || f.reset"
                  (change)="set(f.s.key, $any($event.target).value)"
                >
                  @if (!f.s.required || value(f.s.key) === '') {
                    <option value="" [selected]="value(f.s.key) === ''">–</option>
                  }
                  @for (o of f.s.options; track o) {
                    <option [value]="o" [selected]="value(f.s.key) === o">{{ o }}</option>
                  }
                </select>
              </z-select>
            </z-field>
          }
          @default {
            <z-field
              [label]="f.s.label"
              [for]="f.id"
              [hint]="f.hint"
              [error]="errors()[f.s.key] ?? ''"
            >
              <input
                zInput
                [mono]="f.mono"
                [id]="f.id"
                [type]="f.inputType"
                autocomplete="off"
                spellcheck="false"
                [readOnly]="f.readonly || f.reset"
                [invalid]="!!errors()[f.s.key]"
                [value]="value(f.s.key)"
                (input)="set(f.s.key, $any($event.target).value)"
              />
            </z-field>
          }
        }
        @if (mode() === 'edit' && !f.s.immutable) {
          <div class="z-cluster">
            <button
              zBtn="ghost"
              size="sm"
              type="button"
              [attr.aria-pressed]="f.reset"
              [attr.aria-label]="T.zuruecksetzen + ': ' + f.s.label"
              (click)="toggleReset.emit(f.s.key)"
            >
              <z-icon name="restart_alt" />{{ T.zuruecksetzen }}
            </button>
          </div>
        }
      }
    </div>
  `,
})
export class SettingsForm {
  /** The game template whose settings are shown. */
  readonly template = input.required<GameserverTemplate>();
  /** Current form values (key → value). */
  readonly values = input.required<Readonly<Record<string, string>>>();
  /** Validation errors (key → German message). */
  readonly errors = input<Readonly<Record<string, string>>>({});
  /** `create` for a new instance, `edit` for an installed one. */
  readonly mode = input<'create' | 'edit'>('create');
  /** Secret keys that have a stored value (edit mode). */
  readonly storedSecrets = input<readonly string[]>([]);
  /** Keys marked for "reset to default" (edit mode). */
  readonly resetKeys = input<ReadonlySet<string>>(new Set());
  /** Prefix of the element ids, unique per page. */
  readonly idPrefix = input('gs-setting');

  /** Emitted with the complete values after a change. */
  readonly valuesChange = output<Record<string, string>>();
  /** Emitted with the key whose "reset" mark is toggled. */
  readonly toggleReset = output<string>();

  protected readonly T = TEXTE.gameserver.einstellungen;

  protected readonly fields = computed<FieldView[]>(() => {
    const edit = this.mode() === 'edit';
    const stored = new Set(this.storedSecrets());
    const reset = this.resetKeys();
    return this.template().settings.map((s) => {
      const secret = s.type === GameserverSettingType.SECRET;
      const hints: string[] = [];
      if (s.description) {
        hints.push(s.description);
      }
      if (secret) {
        hints.push(edit && stored.has(s.key) ? this.T.geheim : this.T.geheimNeu);
      } else if (s.type !== GameserverSettingType.BOOL) {
        hints.push(this.T.standard(s.defaultValue));
      }
      if (edit && s.immutable) {
        hints.push(this.T.unveraenderlich);
      }
      return {
        s,
        id: `${this.idPrefix()}-${s.key}`,
        kind:
          s.type === GameserverSettingType.BOOL
            ? 'bool'
            : s.type === GameserverSettingType.ENUM
              ? 'enum'
              : 'text',
        mono:
          s.type === GameserverSettingType.INT || s.type === GameserverSettingType.PORT || secret,
        inputType: secret ? 'password' : 'text',
        readonly: edit && s.immutable,
        hint: hints.join(' '),
        reset: reset.has(s.key),
      } satisfies FieldView;
    });
  });

  protected value(key: string): string {
    return this.values()[key] ?? '';
  }

  protected set(key: string, value: string): void {
    this.valuesChange.emit({ ...this.values(), [key]: value });
  }
}
