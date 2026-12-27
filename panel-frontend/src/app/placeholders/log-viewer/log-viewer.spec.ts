import { TestBed } from '@angular/core/testing';
import { PhLogViewer, priorityStatus, type LogViewerEntry } from './log-viewer';

const entry = (n: number, priority = 6): LogViewerEntry => ({
  id: `c${n}`,
  time: new Date(Date.UTC(2026, 11, 7, 12, 0, n)),
  priority,
  unit: 'nginx.service',
  message: `line ${n}`,
});

function render(inputs: Record<string, unknown>) {
  const fixture = TestBed.createComponent(PhLogViewer);
  fixture.componentRef.setInput('label', 'Protokoll');
  fixture.componentRef.setInput('endLabel', 'Zum Ende');
  for (const [name, value] of Object.entries(inputs)) {
    fixture.componentRef.setInput(name, value);
  }
  fixture.detectChanges();
  return { fixture, el: fixture.nativeElement as HTMLElement };
}

describe('priorityStatus', () => {
  it.each([
    { p: 0, want: 'danger' },
    { p: 3, want: 'danger' },
    { p: 4, want: 'warning' },
    { p: 5, want: 'info' },
    { p: 6, want: 'neutral' },
    { p: 7, want: 'neutral' },
  ])('priority $p is $want', ({ p, want }) => {
    expect(priorityStatus(p)).toBe(want);
  });
});

describe('PhLogViewer', () => {
  it('renders lines with priority badge, source and message', () => {
    const { el } = render({ entries: [entry(1, 3), entry(2, 4)], locale: 'de-DE' });
    const log = el.querySelector('[role="log"]');
    expect(log?.getAttribute('aria-label')).toBe('Protokoll');
    expect(log?.getAttribute('aria-live')).toBe('off');
    const lines = el.querySelectorAll('[data-testid="log-line"]');
    expect(lines).toHaveLength(2);
    expect(lines[0].textContent).toContain('err');
    expect(lines[0].textContent).toContain('nginx.service');
    expect(lines[0].textContent).toContain('line 1');
    expect(lines[0].classList.contains('ph-log__line--danger')).toBe(true);
    expect(lines[1].classList.contains('ph-log__line--warning')).toBe(true);
    expect(lines[0].querySelector('time')?.getAttribute('datetime')).toBe('2026-12-07T12:00:01.000Z');
  });

  it('renders only the newest maxLines entries', () => {
    const { el } = render({ entries: [1, 2, 3, 4, 5].map((n) => entry(n)), maxLines: 2 });
    const text = [...el.querySelectorAll('.ph-log__msg')].map((m) => m.textContent);
    expect(text).toEqual(['line 4', 'line 5']);
  });

  it('shows the empty text and hides the source column on request', () => {
    const { el, fixture } = render({ entries: [], emptyText: 'Nichts da' });
    expect(el.textContent).toContain('Nichts da');
    fixture.componentRef.setInput('entries', [entry(1)]);
    fixture.detectChanges();
    const withUnit = el.querySelector('[data-testid="log-line"]')!;
    expect(withUnit.classList.contains('ph-log__line')).toBe(true);
    expect(withUnit.classList.contains('ph-log__line--no-unit')).toBe(false);
    fixture.componentRef.setInput('showUnit', false);
    fixture.detectChanges();
    expect(el.querySelector('.ph-log__unit')).toBeNull();
    const withoutUnit = el.querySelector('[data-testid="log-line"]')!;
    expect(withoutUnit.classList.contains('ph-log__line')).toBe(true);
    expect(withoutUnit.classList.contains('ph-log__line--neutral')).toBe(true);
    expect(withoutUnit.classList.contains('ph-log__line--no-unit')).toBe(true);
  });

  it('uses custom priority names', () => {
    const { el } = render({ entries: [entry(1, 3)], priorityNames: ['a', 'b', 'c', 'Fehler'] });
    expect(el.querySelector('z-badge')?.textContent?.trim()).toBe('Fehler');
  });

  it('offers the end button when not following and resumes on click', () => {
    const { el, fixture } = render({ entries: [entry(1)], follow: false });
    const changes: boolean[] = [];
    fixture.componentInstance.follow.subscribe((v) => changes.push(v));
    const button = el.querySelector<HTMLButtonElement>('.ph-log__end');
    expect(button?.textContent).toContain('Zum Ende');
    button?.click();
    fixture.detectChanges();
    expect(changes).toEqual([true]);
    expect(el.querySelector('.ph-log__end')).toBeNull();
  });

  it('stops following when scrolled away from the end', () => {
    const { el, fixture } = render({ entries: [entry(1)], follow: true });
    const log = el.querySelector<HTMLElement>('[role="log"]');
    if (!log) {
      throw new Error('no log');
    }
    Object.defineProperty(log, 'scrollHeight', { value: 1000, configurable: true });
    Object.defineProperty(log, 'clientHeight', { value: 200, configurable: true });
    log.scrollTop = 100;
    log.dispatchEvent(new Event('scroll'));
    expect(fixture.componentInstance.follow()).toBe(false);
    log.scrollTop = 800;
    log.dispatchEvent(new Event('scroll'));
    expect(fixture.componentInstance.follow()).toBe(true);
  });
});
