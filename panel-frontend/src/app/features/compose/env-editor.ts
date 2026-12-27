import { ChangeDetectionStrategy, Component, input, model } from '@angular/core';
import {
  ZAlert,
  ZBadge,
  ZButton,
  ZCheckbox,
  ZIcon,
  ZInput,
  ZTable,
  ZTableContainer,
} from 'zenit-ui';
import { newEnvRow, type EnvRow, type EnvValidation } from './compose-model';
import { TEXTE } from '../../i18n/texte';

/**
 * Editor of the environment variables of a stack: one row per variable with
 * name, value and a "secret" flag that masks the value input. Stored
 * variables show no value (the panel never returns one); leaving their
 * value empty keeps it, typing replaces it, the remove button marks the key
 * for removal (undo possible until saving).
 */
@Component({
  selector: 'app-compose-env-editor',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZAlert, ZBadge, ZButton, ZCheckbox, ZIcon, ZInput, ZTable, ZTableContainer],
  template: `
    <div class="z-stack">
      <span class="title-sm">{{ E.umgebung }}</span>
      <span class="caption z-subtle">{{ E.umgebungHinweis }}</span>
      @if (rows().length > 0) {
        <z-table-container [ariaLabel]="E.umgebungTabelle">
          <table zTable>
            <thead>
              <tr>
                <th>{{ E.variable }}</th>
                <th>{{ E.wert }}</th>
                <th>{{ E.geheim }}</th>
                <th>
                  <span class="z-visually-hidden">{{ E.variableEntfernen('') }}</span>
                </th>
              </tr>
            </thead>
            <tbody>
              @for (row of rows(); track row.uid; let i = $index) {
                <tr [class.z-subtle]="row.removed">
                  <td>
                    <input
                      zInput
                      mono
                      autocomplete="off"
                      spellcheck="false"
                      [attr.aria-label]="E.variable + ' ' + (i + 1)"
                      [attr.aria-invalid]="validation()?.rowErrors?.has(row.uid) ? 'true' : null"
                      [attr.aria-describedby]="
                        validation()?.rowErrors?.has(row.uid) ? 'env-err-' + row.uid : null
                      "
                      [readOnly]="row.stored || readonly()"
                      [value]="row.key"
                      (input)="patch(row, { key: $any($event.target).value })"
                    />
                    @if (validation()?.rowErrors?.get(row.uid); as err) {
                      <z-badge status="danger" [id]="'env-err-' + row.uid">{{ err }}</z-badge>
                    }
                  </td>
                  <td>
                    @if (row.removed) {
                      <z-badge status="warning">{{ E.wirdEntfernt }}</z-badge>
                    } @else {
                      <input
                        zInput
                        mono
                        autocomplete="off"
                        spellcheck="false"
                        [type]="row.secret ? 'password' : 'text'"
                        [attr.aria-label]="E.wert + ' ' + (row.key || i + 1)"
                        [placeholder]="row.stored ? E.gespeichert : ''"
                        [readOnly]="readonly()"
                        [value]="row.value"
                        (input)="patch(row, { value: $any($event.target).value })"
                      />
                    }
                  </td>
                  <td>
                    <z-checkbox
                      [ariaLabel]="E.geheimFuer(row.key)"
                      [disabled]="readonly() || row.removed"
                      [checked]="row.secret"
                      (checkedChange)="patch(row, { secret: $event })"
                    />
                  </td>
                  <td>
                    @if (!readonly()) {
                      @if (row.removed) {
                        <button
                          zBtn="ghost"
                          iconOnly
                          size="sm"
                          type="button"
                          [attr.aria-label]="E.variableWiederherstellen(row.key)"
                          (click)="patch(row, { removed: false })"
                        >
                          <z-icon name="undo" />
                        </button>
                      } @else {
                        <button
                          zBtn="ghost"
                          iconOnly
                          size="sm"
                          type="button"
                          [attr.aria-label]="E.variableEntfernen(row.key)"
                          (click)="remove(row)"
                        >
                          <z-icon name="delete" />
                        </button>
                      }
                    }
                  </td>
                </tr>
              }
            </tbody>
          </table>
        </z-table-container>
      }
      @if (validation()?.listError; as err) {
        <z-alert status="danger" icon="error">{{ err }}</z-alert>
      }
      @if (!readonly()) {
        <div>
          <button zBtn="secondary" size="sm" type="button" (click)="add()">
            <z-icon name="add" />{{ E.variableHinzufuegen }}
          </button>
        </div>
      }
    </div>
  `,
})
export class EnvEditor {
  readonly rows = model.required<EnvRow[]>();
  readonly validation = input<EnvValidation | undefined>(undefined);
  readonly readonly = input(false);

  protected readonly E = TEXTE.compose.editor;

  protected patch(row: EnvRow, change: Partial<EnvRow>): void {
    this.rows.update((list) => list.map((r) => (r.uid === row.uid ? { ...r, ...change } : r)));
  }

  protected remove(row: EnvRow): void {
    if (row.stored) {
      this.patch(row, { removed: true, value: '' });
    } else {
      this.rows.update((list) => list.filter((r) => r.uid !== row.uid));
    }
  }

  protected add(): void {
    this.rows.update((list) => [...list, newEnvRow()]);
  }
}
