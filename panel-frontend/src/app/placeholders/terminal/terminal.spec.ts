import { TestBed } from '@angular/core/testing';
import { PhTerminal, type TerminalSize } from './terminal';

function render(inputs: Record<string, unknown> = {}) {
  const fixture = TestBed.createComponent(PhTerminal);
  fixture.componentRef.setInput('label', 'Terminal von web-01');
  fixture.componentRef.setInput('inputLabel', 'Befehlszeile');
  fixture.componentRef.setInput('sendLabel', 'Zeile senden');
  for (const [name, value] of Object.entries(inputs)) {
    fixture.componentRef.setInput(name, value);
  }
  fixture.detectChanges();
  const typed: string[] = [];
  const resized: TerminalSize[] = [];
  fixture.componentInstance.typed.subscribe((d) => typed.push(d));
  fixture.componentInstance.resized.subscribe((s) => resized.push(s));
  const el = fixture.nativeElement as HTMLElement;
  const screen = el.querySelector<HTMLElement>('[data-testid="terminal-screen"]')!;
  const output = () => el.querySelector('[data-testid="terminal-output"]')!.textContent;
  return { fixture, el, screen, output, typed, resized, term: fixture.componentInstance };
}

describe('PhTerminal', () => {
  it('renders written text and bytes, split UTF-8 included', () => {
    const { fixture, output, term } = render();
    term.write('root@web-01:~# ');
    const bytes = new TextEncoder().encode('ü\r\n');
    term.write(bytes.subarray(0, 1));
    term.write(bytes.subarray(1));
    fixture.detectChanges();
    expect(output()).toBe('root@web-01:~# ü\n ');
  });

  it('is a named log region with live announcements off', () => {
    const { screen } = render();
    expect(screen.getAttribute('role')).toBe('log');
    expect(screen.getAttribute('aria-live')).toBe('off');
    expect(screen.getAttribute('aria-label')).toBe('Terminal von web-01');
    expect(screen.tabIndex).toBe(0);
  });

  it('turns keys into terminal bytes and prevents the default', () => {
    const { screen, typed } = render();
    const ctrlC = new KeyboardEvent('keydown', { key: 'c', ctrlKey: true, cancelable: true });
    screen.dispatchEvent(ctrlC);
    screen.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', cancelable: true }));
    const copy = new KeyboardEvent('keydown', {
      key: 'C',
      ctrlKey: true,
      shiftKey: true,
      cancelable: true,
    });
    screen.dispatchEvent(copy);
    expect(typed).toEqual(['\x03', '\r']);
    expect(ctrlC.defaultPrevented).toBe(true);
    expect(copy.defaultPrevented).toBe(false);
  });

  it('sends the input line with Enter and clears it', () => {
    const { el, fixture, typed } = render();
    const line = el.querySelector<HTMLInputElement>('[data-testid="terminal-line"]')!;
    expect(line.getAttribute('aria-label')).toBe('Befehlszeile');
    line.value = 'uptime';
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    fixture.detectChanges();
    expect(typed).toEqual(['uptime\r']);
    expect(line.value).toBe('');
  });

  it('ignores keys while disabled', () => {
    const { screen, typed } = render({ disabled: true });
    screen.dispatchEvent(new KeyboardEvent('keydown', { key: 'a', cancelable: true }));
    expect(typed).toEqual([]);
  });

  it('read-only hides the input line and ignores keys', () => {
    const { el, screen, typed } = render({ readonly: true });
    expect(el.querySelector('[data-testid="terminal-line"]')).toBeNull();
    screen.dispatchEvent(new KeyboardEvent('keydown', { key: 'a', cancelable: true }));
    expect(typed).toEqual([]);
  });

  it('clear empties the screen; dispose ignores later writes', () => {
    const { fixture, output, term } = render();
    term.write('abc');
    term.clear();
    term.write('x');
    fixture.detectChanges();
    expect(output()).toBe('x ');
    term.dispose();
    term.write('later');
    fixture.detectChanges();
    expect(output()).toBe(' ');
  });

  it('measure returns undefined without layout (jsdom)', () => {
    const { term } = render();
    expect(term.measure()).toBeUndefined();
  });
});
