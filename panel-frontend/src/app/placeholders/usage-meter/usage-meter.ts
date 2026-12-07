import { ChangeDetectionStrategy, Component, computed, input } from '@angular/core';

/**
 * PLACEHOLDER for a compact zenit-ui usage meter for table cells, which the
 * library does not offer yet (requested in docs/zenit-ui-requests.md). The
 * library's only bar lives inside `z-metric`, which is sized as a tile of a
 * `z-metrics` row and therefore does not fit into a table cell.
 *
 * Shows the formatted value, a thin bar and an optional second line. The bar
 * is a `role="meter"`; from `warnAt` percent it turns to the warning colour,
 * from `dangerAt` to the danger colour, the same thresholds `z-metric` uses.
 * Colour never carries the meaning alone: the value is always printed. The
 * public API is the one proposed for the library; it is styled with design
 * tokens only.
 */
@Component({
  selector: 'app-ph-usage-meter',
  changeDetection: ChangeDetectionStrategy.OnPush,
  host: { class: 'ph-usage', '[class.ph-usage--muted]': 'muted()' },
  template: `
    <span class="mono">{{ value() }}</span>
    @if (clamped(); as percent) {
      <span
        class="ph-usage__bar"
        [class.ph-usage__bar--warning]="level() === 'warning'"
        [class.ph-usage__bar--danger]="level() === 'danger'"
        role="meter"
        aria-valuemin="0"
        aria-valuemax="100"
        [attr.aria-valuenow]="percent.value"
        [attr.aria-valuetext]="value()"
        [attr.aria-label]="label()"
      >
        <span class="ph-usage__fill" [style.width.%]="percent.value"></span>
      </span>
    }
    @if (sub()) {
      <span class="caption z-subtle">{{ sub() }}</span>
    }
  `,
  styles: `
    :host {
      display: grid;
      gap: var(--space-1);
      min-inline-size: calc(var(--space-8) + var(--space-5));
    }
    :host(.ph-usage--muted) {
      color: var(--text-subtle);
    }
    .ph-usage__bar {
      display: block;
      block-size: var(--space-1);
      border-radius: var(--radius-full);
      background: var(--surface-hover);
      overflow: hidden;
    }
    .ph-usage__fill {
      display: block;
      block-size: 100%;
      background: var(--text-muted);
    }
    .ph-usage__bar--warning .ph-usage__fill {
      background: var(--warning);
    }
    .ph-usage__bar--danger .ph-usage__fill {
      background: var(--danger);
    }
  `,
})
export class PhUsageMeter {
  /** Accessible name of the bar, for example "CPU von web-01". */
  readonly label = input.required<string>();
  /** The figure, already formatted ("42,5 %"). */
  readonly value = input.required<string>();
  /** Usage 0 to 100; `null` renders no bar. Values outside are clamped. */
  readonly percent = input<number | null>(null);
  /** Optional second line, for example "3,4 / 8 GiB". */
  readonly sub = input('');
  /** Percent from which the bar warns. */
  readonly warnAt = input(80);
  /** Percent from which the bar shows danger. */
  readonly dangerAt = input(95);
  /** Shows the whole meter muted, for outdated values. */
  readonly muted = input(false);

  /** Clamped percentage, wrapped so that 0 still renders a bar. */
  protected readonly clamped = computed(() => {
    const p = this.percent();
    if (p === null || !Number.isFinite(p)) {
      return undefined;
    }
    return { value: Math.round(Math.min(100, Math.max(0, p)) * 10) / 10 };
  });

  protected readonly level = computed(() => {
    const p = this.clamped()?.value ?? 0;
    if (p >= this.dangerAt()) {
      return 'danger';
    }
    return p >= this.warnAt() ? 'warning' : 'normal';
  });
}
