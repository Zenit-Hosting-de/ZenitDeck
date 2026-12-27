import { ChangeDetectionStrategy, Component, input, output, signal } from '@angular/core';
import { ZButton, ZField, ZIcon, ZInput } from 'zenit-ui';

let nextCodeBlockId = 0;

/**
 * PLACEHOLDER for a zenit-ui "code block with copy action", which the library
 * does not offer yet (requested in docs/zenit-ui-requests.md).
 *
 * Shows a read-only command or snippet in the mono face and a button that
 * copies it to the clipboard. The public API (inputs and outputs below) is the
 * one proposed for the library, so swapping this for the real component only
 * changes the import. Internally it is built from zenit-ui building blocks
 * only (`z-field`, `textarea[zInput]`, `button[zBtn]`).
 */
@Component({
  selector: 'app-ph-code-block',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZButton, ZField, ZIcon, ZInput],
  template: `
    <div class="z-stack ph-code-block">
      <z-field [label]="label()" [for]="id" [hint]="hint()">
        <textarea
          zInput
          mono
          readonly
          spellcheck="false"
          class="ph-code-block__code"
          [id]="id"
          [rows]="rows()"
          [value]="code()"
          (focus)="selectAll($event)"
        ></textarea>
      </z-field>
      <div class="z-cluster">
        <button zBtn="secondary" size="sm" type="button" [loading]="copying()" (click)="copy()">
          <z-icon name="content_copy" size="sm" />{{ copyLabel() }}
        </button>
      </div>
    </div>
  `,
  styles: `
    .ph-code-block__code {
      resize: none;
      word-break: break-all;
    }
  `,
})
export class PhCodeBlock {
  /** The text to show and copy. */
  readonly code = input.required<string>();
  /** Visible label above the block. */
  readonly label = input.required<string>();
  /** Optional helper text below the block. */
  readonly hint = input('');
  /** Caption of the copy button, a verb with its object ("Befehl kopieren"). */
  readonly copyLabel = input.required<string>();
  /** Visible lines of the block. */
  readonly rows = input(3);

  /** Fires after the text was written to the clipboard. */
  readonly copied = output<void>();
  /** Fires when the clipboard refused the text; the caller explains the manual way. */
  readonly copyFailed = output<unknown>();

  protected readonly id = `ph-code-block-${nextCodeBlockId++}`;
  protected readonly copying = signal(false);

  /** Copies {@link code} to the clipboard and reports the outcome. */
  protected async copy(): Promise<void> {
    this.copying.set(true);
    try {
      await navigator.clipboard.writeText(this.code());
      this.copied.emit();
    } catch (err) {
      this.copyFailed.emit(err);
    } finally {
      this.copying.set(false);
    }
  }

  /** Selects the whole text on focus, so a manual copy takes all of it. */
  protected selectAll(event: FocusEvent): void {
    (event.target as HTMLTextAreaElement).select();
  }
}
