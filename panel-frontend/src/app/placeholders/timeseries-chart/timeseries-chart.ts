import { ChangeDetectionStrategy, Component, computed, inject, input } from '@angular/core';
import { ZDisclosure, ZNum, ZTable, ZTableContainer } from 'zenit-ui';
import { formatDateTime, formatTime } from '../../core/format';
import { formatMetric } from '../../core/metrics/units';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { TEXTE } from '../../i18n/texte';
import {
  niceCeil,
  niceCeilBinary,
  seriesPath,
  seriesStats,
  timeTicks,
  type ChartRange,
  type ChartSeries,
  type PlotBox,
} from './chart-geometry';

export type { ChartPoint, ChartRange, ChartSeries } from './chart-geometry';

/** Size of the SVG viewBox; the SVG scales to the width of its container. */
const VIEW = { width: 640, height: 200 } as const;
/** Plot area inside the viewBox, leaving room for the axis labels. */
const BOX: PlotBox = { left: 72, top: 8, width: 560, height: 164 };
const Y_TICKS = [0, 0.25, 0.5, 0.75, 1] as const;
const X_TICKS = 5;
/** Number of chart colour tokens (`--chart-1` … `--chart-4`). */
const COLOURS = 4;
const DAY_MS = 86_400_000;

/**
 * PLACEHOLDER for a zenit-ui time-series chart, which the library does not
 * offer yet (`z-cost-chart` draws one fixed cost curve only); requested in
 * docs/zenit-ui-requests.md.
 *
 * Draws one or more series over a fixed time range as lines in the chart
 * tokens `--chart-1` to `--chart-4` (from the fifth series on dashed), with a
 * horizontal grid, axis labels and a legend that prints the latest value.
 * Gaps in the data stay gaps. Every number is repeated in a table inside a
 * `z-disclosure`, so nothing depends on reading the lines. The public API is
 * the one proposed for the library; styles use design tokens only.
 */
@Component({
  selector: 'app-ph-timeseries-chart',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZDisclosure, ZNum, ZTable, ZTableContainer],
  host: { class: 'ph-chart' },
  template: `
    <h3 class="title-sm">{{ title() }}</h3>
    @if (hasData()) {
      <ul class="ph-chart__legend caption">
        @for (s of view(); track s.label) {
          <li>
            <span [class]="s.swatchClass" aria-hidden="true"></span>
            <span>{{ s.label }}</span>
            <span class="mono-sm z-muted">{{ s.lastText }}</span>
          </li>
        }
      </ul>
      <svg
        [attr.viewBox]="viewBox"
        role="img"
        [attr.aria-label]="description()"
        preserveAspectRatio="xMidYMid meet"
      >
        @for (tick of yTicks(); track tick.y) {
          <line class="ph-chart__grid" [attr.x1]="box.left" [attr.x2]="box.left + box.width" [attr.y1]="tick.y" [attr.y2]="tick.y" />
          <text class="mono-sm ph-chart__axis" [attr.x]="box.left - 8" [attr.y]="tick.y + 4" text-anchor="end">{{ tick.text }}</text>
        }
        @for (tick of xTicks(); track tick.x) {
          <text class="mono-sm ph-chart__axis" [attr.x]="tick.x" [attr.y]="viewHeight - 4" [attr.text-anchor]="tick.anchor">{{ tick.text }}</text>
        }
        @for (s of view(); track s.label) {
          <path [attr.d]="s.path" [class]="s.lineClass" />
        }
      </svg>
      <z-disclosure [title]="T.tabelle" [summary]="T.tabelleZusammenfassung">
        <z-table-container [ariaLabel]="T.tabelleRegion(title())">
          <table zTable>
            <thead>
              <tr>
                <th>{{ T.reihe }}</th>
                <th zNum>{{ T.letzter }}</th>
                <th zNum>{{ T.mittel }}</th>
                <th zNum>{{ T.maximum }}</th>
              </tr>
            </thead>
            <tbody>
              @for (s of view(); track s.label) {
                <tr>
                  <td>{{ s.label }}</td>
                  <td zNum>{{ s.lastText }}</td>
                  <td zNum>{{ s.meanText }}</td>
                  <td zNum>{{ s.maxText }}</td>
                </tr>
              }
            </tbody>
          </table>
        </z-table-container>
      </z-disclosure>
    } @else {
      <p class="z-muted body-sm">{{ emptyText() }}</p>
    }
  `,
  styles: `
    :host {
      display: grid;
      gap: var(--space-3);
      min-inline-size: 0;
    }
    h3 {
      margin: 0;
    }
    svg {
      display: block;
      inline-size: 100%;
      block-size: auto;
      overflow: visible;
    }
    .ph-chart__legend {
      display: flex;
      flex-wrap: wrap;
      gap: var(--space-2) var(--space-4);
      margin: 0;
      padding: 0;
      list-style: none;
    }
    .ph-chart__legend li {
      display: inline-flex;
      align-items: center;
      gap: var(--space-2);
    }
    .ph-chart__swatch {
      display: inline-block;
      inline-size: var(--space-3);
      block-size: var(--space-1);
      border-radius: var(--radius-full);
    }
    .ph-chart__grid {
      stroke: var(--border);
      stroke-width: 1;
    }
    .ph-chart__axis {
      fill: var(--text-subtle);
    }
    .ph-chart__line {
      fill: none;
      stroke-width: 2;
      stroke-linejoin: round;
      stroke-linecap: round;
    }
    .ph-chart__c0 { stroke: var(--chart-1); background: var(--chart-1); color: var(--chart-1); }
    .ph-chart__c1 { stroke: var(--chart-2); background: var(--chart-2); color: var(--chart-2); }
    .ph-chart__c2 { stroke: var(--chart-3); background: var(--chart-3); color: var(--chart-3); }
    .ph-chart__c3 { stroke: var(--chart-4); background: var(--chart-4); color: var(--chart-4); }
    .ph-chart__swatch--dashed {
      block-size: 0;
      border-block-start: 2px dashed currentColor;
      border-radius: 0;
      background: transparent;
    }
    .ph-chart__dashed {
      stroke-dasharray: 6 4;
    }
  `,
})
export class PhTimeseriesChart {
  private readonly locale = inject(APP_SETTINGS).locale;

  /** Heading above the chart, for example "CPU-Auslastung". */
  readonly title = input.required<string>();
  /** The series to draw, in legend order. */
  readonly series = input.required<readonly ChartSeries[]>();
  /** Unit of all series, as the panel names it ("percent", "bytes", "bytes_per_second", "load", …). */
  readonly unit = input.required<string>();
  /** Time window of the x axis. */
  readonly range = input.required<ChartRange>();
  /** Fixed upper bound of the y axis; `null` derives a rounded one from the data. */
  readonly yMax = input<number | null>(null);
  /** Text shown instead of the chart when no series has a point. */
  readonly emptyText = input.required<string>();

  protected readonly T = TEXTE.diagramm;
  protected readonly viewBox = `0 0 ${VIEW.width} ${VIEW.height}`;
  protected readonly viewHeight = VIEW.height;
  protected readonly box = BOX;

  protected readonly hasData = computed(() => this.series().some((s) => s.points.length > 0));

  private readonly axisMax = computed(() => {
    const fixed = this.yMax();
    if (fixed !== null && fixed > 0) {
      return fixed;
    }
    let max = 0;
    for (const s of this.series()) {
      for (const p of s.points) {
        if (Number.isFinite(p.value) && p.value > max) {
          max = p.value;
        }
      }
    }
    const binary = this.unit() === 'bytes' || this.unit() === 'bytes_per_second';
    return binary ? niceCeilBinary(max) : niceCeil(max);
  });

  protected readonly yTicks = computed(() => {
    const max = this.axisMax();
    return Y_TICKS.map((share) => ({
      y: BOX.top + BOX.height - share * BOX.height,
      text: formatMetric(this.unit(), share * max, this.locale),
    }));
  });

  protected readonly xTicks = computed(() => {
    const range = this.range();
    const span = range.to.getTime() - range.from.getTime();
    const withDate = span > DAY_MS;
    return timeTicks(range, X_TICKS).map((time, i, all) => ({
      x: BOX.left + (BOX.width * i) / (all.length - 1),
      anchor: i === 0 ? 'start' : i === all.length - 1 ? 'end' : 'middle',
      text: formatTime(time, this.locale, withDate),
    }));
  });

  protected readonly view = computed(() => {
    const range = this.range();
    const max = this.axisMax();
    const unit = this.unit();
    const none = TEXTE.server.unbekannt;
    return this.series().map((s, i) => {
      const stats = seriesStats(s.points);
      const colour = `ph-chart__c${i % COLOURS}`;
      const dashed = i >= COLOURS;
      return {
        label: s.label,
        path: seriesPath(s.points, range, max, BOX),
        lineClass: `ph-chart__line ${colour}${dashed ? ' ph-chart__dashed' : ''}`,
        swatchClass: `ph-chart__swatch ${colour}${dashed ? ' ph-chart__swatch--dashed' : ''}`,
        lastText: stats ? formatMetric(unit, stats.last, this.locale) : none,
        meanText: stats ? formatMetric(unit, stats.mean, this.locale) : none,
        maxText: stats ? formatMetric(unit, stats.max, this.locale) : none,
      };
    });
  });

  protected readonly description = computed(() => {
    const range = this.range();
    const parts = this.view().map((s) => TEXTE.diagramm.reiheBeschreibung(s.label, s.lastText, s.maxText));
    return TEXTE.diagramm.beschreibung(
      this.title(),
      formatDateTime(range.from, this.locale),
      formatDateTime(range.to, this.locale),
      parts.join('; '),
    );
  });
}
