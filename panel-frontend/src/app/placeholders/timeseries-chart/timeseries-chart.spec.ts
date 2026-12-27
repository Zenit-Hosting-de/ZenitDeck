import { TestBed } from '@angular/core/testing';
import { PhTimeseriesChart, type ChartSeries } from './timeseries-chart';

const FROM = new Date('2026-12-07T11:00:00Z');
const TO = new Date('2026-12-07T12:00:00Z');
const at = (min: number) => new Date(FROM.getTime() + min * 60_000);

function render(series: ChartSeries[], yMax: number | null = null): HTMLElement {
  const fixture = TestBed.createComponent(PhTimeseriesChart);
  fixture.componentRef.setInput('title', 'CPU-Auslastung');
  fixture.componentRef.setInput('series', series);
  fixture.componentRef.setInput('unit', 'percent');
  fixture.componentRef.setInput('range', { from: FROM, to: TO });
  fixture.componentRef.setInput('yMax', yMax);
  fixture.componentRef.setInput('emptyText', 'Keine Daten');
  fixture.detectChanges();
  return fixture.nativeElement as HTMLElement;
}

describe('PhTimeseriesChart', () => {
  it('draws one path per series with legend and table', () => {
    const el = render(
      [
        { label: 'CPU', points: [{ time: at(0), value: 10 }, { time: at(30), value: 50 }] },
        { label: 'Steal', points: [{ time: at(0), value: 1 }] },
      ],
      100,
    );
    expect(el.querySelector('h3')?.textContent).toBe('CPU-Auslastung');
    expect(el.querySelectorAll('path')).toHaveLength(2);
    expect(el.querySelector('path')?.getAttribute('d')).toMatch(/^M72,/);
    const svg = el.querySelector('svg[role="img"]');
    expect(svg?.getAttribute('aria-label')).toContain('CPU: zuletzt 50');
    const rows = [...el.querySelectorAll('tbody tr')].map((tr) => tr.textContent?.replace(/\s+/g, ' ').trim());
    expect(rows[0]).toContain('CPU');
    expect(el.querySelectorAll('.ph-chart__legend li')).toHaveLength(2);
    // Y axis runs to the fixed maximum.
    expect(el.textContent).toContain('100');
  });

  it('shows the empty text without points', () => {
    const el = render([{ label: 'CPU', points: [] }]);
    expect(el.querySelector('svg')).toBeNull();
    expect(el.textContent).toContain('Keine Daten');
  });

  it('marks legend swatches as dashed starting from the fifth series', () => {
    const series: ChartSeries[] = Array.from({ length: 5 }, (_, i) => ({
      label: `S${i + 1}`,
      points: [{ time: at(0), value: i + 1 }],
    }));
    const el = render(series);
    const swatches = [...el.querySelectorAll('.ph-chart__swatch')];
    const paths = [...el.querySelectorAll('path')];
    expect(swatches).toHaveLength(5);
    expect(swatches[0].classList.contains('ph-chart__swatch--dashed')).toBe(false);
    expect(paths[0].classList.contains('ph-chart__dashed')).toBe(false);
    expect(swatches[4].classList.contains('ph-chart__swatch--dashed')).toBe(true);
    expect(paths[4].classList.contains('ph-chart__dashed')).toBe(true);
  });

  it('handles large series without stack overflow', () => {
    const points = Array.from({ length: 200_000 }, (_, i) => ({
      time: new Date(FROM.getTime() + (i / 200_000) * 3_600_000),
      value: i === 150_000 ? 95 : 10,
    }));
    const el = render([{ label: 'Big', points }]);
    expect(el.textContent).toContain('100');
  });
});
