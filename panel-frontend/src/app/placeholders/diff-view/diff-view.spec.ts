import { TestBed } from '@angular/core/testing';
import { PhDiffView, diffLines } from './diff-view';

describe('diffLines', () => {
  it.each([
    { line: '+++ planned', kind: 'header' },
    { line: '--- current', kind: 'header' },
    { line: '@@ -1,2 +1,3 @@', kind: 'hunk' },
    { line: '+  tcp dport 22 accept', kind: 'added' },
    { line: '-  tcp dport 80 accept', kind: 'removed' },
    { line: ' chain input {', kind: 'context' },
    { line: '', kind: 'context' },
  ])('classifies "$line" as $kind', ({ line, kind }) => {
    expect(diffLines(`${line}\nx`)[0]?.kind).toBe(kind);
  });

  it('treats every line as context in plain mode and drops the final newline', () => {
    expect(diffLines('+a\n-b\n', 'plain')).toEqual([
      { kind: 'context', text: '+a' },
      { kind: 'context', text: '-b' },
    ]);
    expect(diffLines('')).toEqual([]);
  });
});

describe('PhDiffView', () => {
  function render(inputs: Record<string, unknown>): HTMLElement {
    const fixture = TestBed.createComponent(PhDiffView);
    for (const [name, value] of Object.entries(inputs)) {
      fixture.componentRef.setInput(name, value);
    }
    fixture.detectChanges();
    return fixture.nativeElement as HTMLElement;
  }

  it('renders a labelled, focusable region with classified lines', () => {
    const el = render({ text: '@@ x @@\n+added\n-removed\n same', label: 'Änderung' });
    const region = el.querySelector('[role="region"]');
    expect(region?.getAttribute('aria-label')).toBe('Änderung');
    expect(region?.getAttribute('tabindex')).toBe('0');
    const kinds = [...el.querySelectorAll('[data-kind]')].map((s) => s.getAttribute('data-kind'));
    expect(kinds).toEqual(['hunk', 'added', 'removed', 'context']);
    expect(el.querySelector('.ph-diff__line--added')?.textContent).toBe('+added');
  });

  it('shows the empty text without content', () => {
    const el = render({ text: '', label: 'x', emptyText: 'Nichts da' });
    expect(el.querySelector('[role="region"]')).toBeNull();
    expect(el.textContent).toContain('Nichts da');
  });
});
