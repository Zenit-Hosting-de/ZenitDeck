import { Component, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { PhCodeEditor, indentText } from './code-editor';

describe('indentText', () => {
  it.each([
    {
      name: 'inserts at the cursor',
      value: 'a: 1',
      start: 0,
      end: 0,
      outdent: false,
      expected: { value: '  a: 1', start: 2, end: 2 },
    },
    {
      name: 'indents selected lines',
      value: 'a\nb\nc',
      start: 0,
      end: 3,
      outdent: false,
      expected: { value: '  a\n  b\nc', start: 2, end: 7 },
    },
    {
      name: 'outdents selected lines',
      value: '  a\n b\nc',
      start: 0,
      end: 6,
      outdent: true,
      expected: { value: 'a\nb\nc', start: 0, end: 3 },
    },
    {
      name: 'outdents the cursor line',
      value: 'x\n  y',
      start: 4,
      end: 4,
      outdent: true,
      expected: { value: 'x\ny', start: 2, end: 2 },
    },
    {
      name: 'leaves unindented lines',
      value: 'a',
      start: 1,
      end: 1,
      outdent: true,
      expected: { value: 'a', start: 1, end: 1 },
    },
  ])('$name', ({ value, start, end, outdent, expected }) => {
    expect(indentText(value, start, end, outdent)).toEqual(expected);
  });
});

@Component({
  imports: [PhCodeEditor],
  template: `<app-ph-code-editor label="Werte" [readonly]="readonly()" [(value)]="value" />`,
})
class Host {
  readonly readonly = signal(false);
  readonly value = signal('a: 1');
}

describe('PhCodeEditor', () => {
  async function setup(readonly: boolean) {
    const fixture = TestBed.createComponent(Host);
    fixture.componentInstance.readonly.set(readonly);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    return { fixture, el: fixture.nativeElement as HTMLElement };
  }

  it('shows a read-only region', async () => {
    const { el } = await setup(true);
    expect(el.querySelector('[data-testid="code-view"]')?.textContent).toBe('a: 1');
    expect(el.querySelector('textarea')).toBeNull();
  });

  it('indents on Tab and lets Escape then Tab leave the field', async () => {
    const { fixture, el } = await setup(false);
    const area = el.querySelector<HTMLTextAreaElement>('[data-testid="code-editor"]')!;
    area.setSelectionRange(0, 0);
    const tab = new KeyboardEvent('keydown', { key: 'Tab', cancelable: true });
    area.dispatchEvent(tab);
    expect(tab.defaultPrevented).toBe(true);
    expect(fixture.componentInstance.value()).toBe('  a: 1');
    area.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }));
    const leave = new KeyboardEvent('keydown', { key: 'Tab', cancelable: true });
    area.dispatchEvent(leave);
    expect(leave.defaultPrevented).toBe(false);
  });

  it('writes typed input back', async () => {
    const { fixture, el } = await setup(false);
    const area = el.querySelector<HTMLTextAreaElement>('textarea')!;
    area.value = 'b: 2';
    area.dispatchEvent(new Event('input'));
    expect(fixture.componentInstance.value()).toBe('b: 2');
  });
});
