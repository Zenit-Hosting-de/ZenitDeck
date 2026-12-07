import { TestBed } from '@angular/core/testing';
import { PhUsageMeter } from './usage-meter';

function render(inputs: Record<string, unknown>): HTMLElement {
  const fixture = TestBed.createComponent(PhUsageMeter);
  for (const [name, value] of Object.entries(inputs)) {
    fixture.componentRef.setInput(name, value);
  }
  fixture.detectChanges();
  return fixture.nativeElement as HTMLElement;
}

describe('PhUsageMeter', () => {
  it.each([
    { percent: 10, now: '10', cls: '' },
    { percent: 80, now: '80', cls: 'ph-usage__bar--warning' },
    { percent: 97.25, now: '97.3', cls: 'ph-usage__bar--danger' },
    { percent: 140, now: '100', cls: 'ph-usage__bar--danger' },
    { percent: -3, now: '0', cls: '' },
  ])('renders $percent % as a meter', ({ percent, now, cls }) => {
    const el = render({ label: 'CPU von web-01', value: 'x', percent });
    const meter = el.querySelector('[role="meter"]');
    expect(meter?.getAttribute('aria-valuenow')).toBe(now);
    expect(meter?.getAttribute('aria-label')).toBe('CPU von web-01');
    expect(meter?.getAttribute('aria-valuetext')).toBe('x');
    for (const name of ['ph-usage__bar--warning', 'ph-usage__bar--danger']) {
      expect(meter?.classList.contains(name)).toBe(name === cls);
    }
  });

  it('renders no bar without a percentage and shows the second line', () => {
    const el = render({ label: 'Disk', value: '–', percent: null, sub: '/var', muted: true });
    expect(el.querySelector('[role="meter"]')).toBeNull();
    expect(el.textContent).toContain('/var');
    expect(el.classList.contains('ph-usage--muted')).toBe(true);
  });

  it('honours custom thresholds', () => {
    const el = render({ label: 'RAM', value: '60 %', percent: 60, warnAt: 50, dangerAt: 70 });
    expect(el.querySelector('.ph-usage__bar--warning')).not.toBeNull();
  });
});
