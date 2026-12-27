import { ChangeDetectionStrategy, Component, computed, input } from '@angular/core';

/** Kind of one line of a unified diff. */
export type DiffLineKind = 'added' | 'removed' | 'hunk' | 'header' | 'context';

/** One classified line. */
export interface DiffLine {
  readonly kind: DiffLineKind;
  readonly text: string;
}

/**
 * Classifies the lines of a unified diff. In `plain` mode every line is
 * context (a full configuration without markers).
 */
export function diffLines(text: string, mode: 'diff' | 'plain' = 'diff'): DiffLine[] {
  if (text === '') {
    return [];
  }
  const lines = text.replace(/\n$/, '').split('\n');
  return lines.map((line) => {
    if (mode === 'plain') {
      return { kind: 'context', text: line };
    }
    if (line.startsWith('+++') || line.startsWith('---')) {
      return { kind: 'header', text: line };
    }
    if (line.startsWith('@@')) {
      return { kind: 'hunk', text: line };
    }
    if (line.startsWith('+')) {
      return { kind: 'added', text: line };
    }
    if (line.startsWith('-')) {
      return { kind: 'removed', text: line };
    }
    return { kind: 'context', text: line };
  });
}

/**
 * PLACEHOLDER for a zenit-ui "diff/code view", which the library does not
 * offer yet (requested in docs/zenit-ui-requests.md, "Diff-Ansicht").
 *
 * Shows a unified diff (or, with `mode="plain"`, a whole configuration) in
 * the mono face: added lines on `--success-subtle`, removed lines on
 * `--danger-subtle`, hunk headers muted. The leading "+"/"-" stays visible,
 * so the meaning never depends on colour alone. The block is a focusable,
 * labelled region that scrolls vertically; long lines wrap, the page never
 * scrolls sideways. Only zenit-ui tokens, no library of its own.
 */
@Component({
  selector: 'app-ph-diff-view',
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (lines().length === 0) {
      <p class="body-sm z-subtle ph-diff__empty">{{ emptyText() }}</p>
    } @else {
      <pre
        class="ph-diff mono-sm"
        role="region"
        tabindex="0"
        [attr.aria-label]="label()"
        data-testid="diff-view"
      ><code>@for (line of lines(); track $index) {<span [class]="'ph-diff__line ph-diff__line--' + line.kind" [attr.data-kind]="line.kind">{{ line.text || ' ' }}</span>}</code></pre>
    }
  `,
  styles: `
    :host {
      display: block;
    }
    .ph-diff {
      margin: 0;
      max-block-size: var(--ph-diff-height, calc(var(--space-9) * 6));
      overflow-y: auto;
      overflow-x: hidden;
      padding: var(--space-2) 0;
      background: var(--surface);
      border: 1px solid var(--border);
      border-radius: var(--radius-md);
      color: var(--text);
      font-family: var(--font-mono);
    }
    .ph-diff code {
      display: block;
      font: inherit;
    }
    .ph-diff__line {
      display: block;
      padding-inline: var(--space-3);
      white-space: pre-wrap;
      overflow-wrap: anywhere;
      content-visibility: auto;
      contain-intrinsic-size: auto none auto 1.25rem;
    }
    .ph-diff__line--added {
      background: var(--success-subtle);
    }
    .ph-diff__line--removed {
      background: var(--danger-subtle);
    }
    .ph-diff__line--hunk,
    .ph-diff__line--header {
      color: var(--text-muted);
    }
    .ph-diff__empty {
      margin: 0;
    }
  `,
})
export class PhDiffView {
  /** The unified diff (or configuration with `mode="plain"`). */
  readonly text = input.required<string>();
  /** Accessible name of the region, e.g. "Änderung im Format des Backends". */
  readonly label = input.required<string>();
  /** Shown instead of the block when `text` is empty. */
  readonly emptyText = input('');
  /** `diff` marks +/- lines; `plain` shows every line neutral. */
  readonly mode = input<'diff' | 'plain'>('diff');

  protected readonly lines = computed(() => diffLines(this.text(), this.mode()));
}
