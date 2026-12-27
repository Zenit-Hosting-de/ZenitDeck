import {
  ChangeDetectionStrategy,
  Component,
  booleanAttribute,
  computed,
  input,
  model,
  numberAttribute,
} from '@angular/core';
import { ZField, ZInput } from 'zenit-ui';

let nextCodeEditorId = 0;

/** Number of spaces Tab inserts (YAML forbids tab characters for indentation). */
const INDENT = '  ';

/**
 * Inserts the indent at the cursor (or before every selected line) of a
 * textarea value. Returns the new value and selection; pure for the tests.
 */
export function indentText(
  value: string,
  start: number,
  end: number,
  outdent: boolean,
): { value: string; start: number; end: number } {
  const lineStart = start > 0 ? value.lastIndexOf('\n', start - 1) + 1 : 0;
  if (start === end && !outdent) {
    return {
      value: value.slice(0, start) + INDENT + value.slice(end),
      start: start + INDENT.length,
      end: start + INDENT.length,
    };
  }
  const effectiveEnd = end > start && value[end - 1] === '\n' ? end - 1 : end;
  const nextNewline = value.indexOf('\n', effectiveEnd);
  const lineEnd = outdent ? (nextNewline === -1 ? value.length : nextNewline) : end;
  const block = value.slice(lineStart, lineEnd);
  const lines = block.split('\n');
  let firstDelta = 0;
  let total = 0;
  let lastLineStart = lineStart;
  let lastLineRemoved = 0;
  let offset = lineStart;
  const changed = lines.map((line, i) => {
    if (outdent) {
      const remove = line.startsWith(INDENT) ? INDENT.length : line.startsWith(' ') ? 1 : 0;
      if (i === 0) {
        firstDelta = -remove;
      }
      lastLineStart = offset;
      lastLineRemoved = remove;
      total -= remove;
      offset += line.length + 1;
      return line.slice(remove);
    }
    if (i === 0) {
      firstDelta = INDENT.length;
    }
    total += INDENT.length;
    offset += line.length + 1;
    return INDENT + line;
  });
  const newStart = Math.max(lineStart, start + firstDelta);
  let newEnd = end + total;
  if (outdent) {
    if (end > start && value[end - 1] === '\n') {
      newEnd = Math.max(newStart, end + total);
    } else {
      const removedBeforeLast = total + lastLineRemoved;
      const endInLastLine = end - lastLineStart;
      const removedBeforeEnd = Math.min(endInLastLine, lastLineRemoved);
      newEnd = Math.max(newStart, end + removedBeforeLast - removedBeforeEnd);
    }
  }
  return {
    value: value.slice(0, lineStart) + changed.join('\n') + value.slice(lineEnd),
    start: newStart,
    end: newEnd,
  };
}

/**
 * PLACEHOLDER for a zenit-ui code editor ("YAML-/Code-Editor", requested in
 * docs/zenit-ui-requests.md), which the library does not offer yet.
 *
 * Edits or shows YAML, JSON or plain text in the mono face:
 * - editable: `textarea[zInput] mono` in a `z-field` (label, hint, error).
 *   Tab indents by two spaces (Shift+Tab outdents, also a selected block);
 *   after Escape the next Tab leaves the field, so the keyboard is never
 *   trapped. No syntax highlighting, no folding.
 * - `readonly`: a focusable, labelled `pre` region that scrolls vertically;
 *   long lines wrap, the page never scrolls sideways.
 *
 * Stable API (the later `z-code-editor` keeps it): inputs `label`
 * (required), `language` ('yaml' | 'json' | 'text', informational),
 * `readonly`, `rows`, `hint`, `error`, `placeholder`, two-way `value`.
 * Built only from zenit-ui building blocks and tokens.
 */
@Component({
  selector: 'app-ph-code-editor',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZField, ZInput],
  template: `
    @if (readonly()) {
      <div class="z-stack ph-code">
        <span class="title-sm" [id]="id + '-label'">{{ label() }}</span>
        @if (value()) {
          <pre
            class="ph-code__view mono-sm"
            role="region"
            tabindex="0"
            data-testid="code-view"
            [attr.aria-labelledby]="id + '-label'"
            [attr.data-language]="language()"
            >{{ value() }}</pre>
        } @else {
          <p class="body-sm z-subtle">{{ emptyText() }}</p>
        }
        @if (hint()) {
          <span class="caption z-subtle">{{ hint() }}</span>
        }
      </div>
    } @else {
      <z-field [label]="label()" [for]="id" [hint]="hint()" [error]="error()">
        <textarea
          zInput
          mono
          class="ph-code__edit"
          spellcheck="false"
          autocomplete="off"
          autocapitalize="off"
          data-testid="code-editor"
          [id]="id"
          [rows]="rows()"
          [attr.data-language]="language()"
          [attr.maxlength]="maxLength() > 0 ? maxLength() : null"
          [placeholder]="placeholder()"
          [value]="value()"
          (input)="onInput($event)"
          (keydown)="onKey($event)"
        ></textarea>
      </z-field>
      <span class="caption z-subtle">{{ status() }}</span>
    }
  `,
  styles: `
    :host {
      display: block;
    }
    .ph-code__view {
      margin: 0;
      max-block-size: var(--ph-code-height, calc(var(--space-9) * 7));
      overflow-y: auto;
      overflow-x: hidden;
      padding: var(--space-3);
      background: var(--surface);
      border: 1px solid var(--border);
      border-radius: var(--radius-md);
      color: var(--text);
      white-space: pre-wrap;
      overflow-wrap: anywhere;
    }
    .ph-code__edit {
      resize: vertical;
      white-space: pre;
      overflow-wrap: normal;
      tab-size: 2;
    }
  `,
})
export class PhCodeEditor {
  /** Visible label (editable) or heading of the region (readonly). */
  readonly label = input.required<string>();
  /** Content, two-way bindable. */
  readonly value = model('');
  /** Shows the content read-only. */
  readonly readonly = input(false, { transform: booleanAttribute });
  /** Visible lines of the editor. */
  readonly rows = input(16, { transform: numberAttribute });
  /** Language of the content; informational until the library highlights it. */
  readonly language = input<'yaml' | 'json' | 'text'>('yaml');
  readonly hint = input('');
  /** Error sentence of the surrounding field; empty shows the hint. */
  readonly error = input('');
  readonly placeholder = input('');
  /** Shown instead of an empty read-only block. */
  readonly emptyText = input('');
  /** Upper bound of characters; 0 means none. */
  readonly maxLength = input(0, { transform: numberAttribute });
  /** Formats the status line (lines, characters); German by default. */
  readonly statusText = input<(lines: number, chars: number) => string>(
    (lines, chars) =>
      `${lines} Zeilen, ${chars} Zeichen. Tab rückt ein, Escape und Tab verlassen das Feld.`,
  );

  protected readonly id = `ph-code-editor-${nextCodeEditorId++}`;
  protected readonly status = computed(() => {
    const v = this.value();
    return this.statusText()(v === '' ? 0 : v.split('\n').length, v.length);
  });

  private escaped = false;

  protected onInput(event: Event): void {
    this.value.set((event.target as HTMLTextAreaElement).value);
  }

  protected onKey(event: KeyboardEvent): void {
    if (event.key === 'Escape') {
      this.escaped = true;
      return;
    }
    if (event.key !== 'Tab' || event.ctrlKey || event.altKey || event.metaKey) {
      this.escaped = false;
      return;
    }
    if (this.escaped) {
      this.escaped = false;
      return;
    }
    event.preventDefault();
    const area = event.target as HTMLTextAreaElement;
    const prev = area.value;
    const next = indentText(prev, area.selectionStart, area.selectionEnd, event.shiftKey);
    if (next.value === prev) {
      area.setSelectionRange(next.start, next.end);
      return;
    }
    let prefix = 0;
    const minLen = Math.min(prev.length, next.value.length);
    while (prefix < minLen && prev[prefix] === next.value[prefix]) {
      prefix++;
    }
    let suffix = 0;
    while (
      suffix < minLen - prefix &&
      prev[prev.length - 1 - suffix] === next.value[next.value.length - 1 - suffix]
    ) {
      suffix++;
    }
    const replaceEnd = prev.length - suffix;
    const replacement = next.value.slice(prefix, next.value.length - suffix);
    const doc = area.ownerDocument;
    let applied = false;
    if (typeof doc.execCommand === 'function') {
      area.setSelectionRange(prefix, replaceEnd);
      applied =
        replacement.length > 0
          ? doc.execCommand('insertText', false, replacement)
          : doc.execCommand('delete');
    }
    if (!applied) {
      area.value = next.value;
    }
    area.setSelectionRange(next.start, next.end);
    this.value.set(area.value);
  }
}
