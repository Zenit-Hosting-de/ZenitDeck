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

function stubRaf() {
  const queue = new Map<number, FrameRequestCallback>();
  let nextId = 1;
  const raf = vi.spyOn(globalThis, 'requestAnimationFrame').mockImplementation((cb) => {
    const id = nextId++;
    queue.set(id, cb);
    return id;
  });
  const caf = vi.spyOn(globalThis, 'cancelAnimationFrame').mockImplementation((id) => {
    queue.delete(id);
  });
  const flush = () => {
    const pending = [...queue.values()];
    queue.clear();
    for (const cb of pending) {
      cb(performance.now());
    }
  };
  return { raf, caf, queue, flush };
}

describe('PhTerminal', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('renders written text and bytes, split UTF-8 included, batched in one frame', () => {
    const frames = stubRaf();
    const { fixture, output, term } = render();
    frames.raf.mockClear();
    frames.caf.mockClear();
    frames.queue.clear();
    term.write('root@web-01:~# ');
    const bytes = new TextEncoder().encode('ü\r\n');
    term.write(bytes.subarray(0, 1));
    term.write(bytes.subarray(1));
    expect(frames.raf).toHaveBeenCalledTimes(1);
    fixture.detectChanges();
    expect(output()).toBe(' ');
    frames.flush();
    fixture.detectChanges();
    expect(output()).toBe('root@web-01:~# ü\n ');
  });

  it('falls back to synchronous rendering when requestAnimationFrame is unavailable', () => {
    vi.stubGlobal('requestAnimationFrame', undefined);
    const { fixture, output, term } = render();
    term.write('sync output');
    fixture.detectChanges();
    expect(output()).toBe('sync output ');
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

  it('clear empties the screen and cancels pending frame; dispose ignores later writes', () => {
    const frames = stubRaf();
    const { fixture, output, term } = render();
    frames.raf.mockClear();
    frames.caf.mockClear();
    frames.queue.clear();
    term.write('abc');
    const firstId = frames.raf.mock.results[0].value as number;
    expect(frames.queue.has(firstId)).toBe(true);
    term.clear();
    expect(frames.caf).toHaveBeenCalledTimes(1);
    expect(frames.caf).toHaveBeenCalledWith(firstId);
    expect(frames.queue.has(firstId)).toBe(false);
    term.write('x');
    frames.flush();
    fixture.detectChanges();
    expect(output()).toBe('x ');
    frames.raf.mockClear();
    frames.caf.mockClear();
    term.write('queued');
    const queuedId = frames.raf.mock.results[0].value as number;
    term.dispose();
    expect(frames.caf).toHaveBeenCalledWith(queuedId);
    term.write('later');
    frames.flush();
    fixture.detectChanges();
    expect(output()).toBe(' ');
  });

  it('measure returns undefined without layout (jsdom)', () => {
    const { term } = render();
    expect(term.measure()).toBeUndefined();
  });
});
