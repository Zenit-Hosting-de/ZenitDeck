import { TestBed } from '@angular/core/testing';
import { PhCodeBlock } from './code-block';

function render(inputs: Record<string, unknown> = {}) {
  const fixture = TestBed.createComponent(PhCodeBlock);
  fixture.componentRef.setInput('code', 'echo hi');
  fixture.componentRef.setInput('label', 'Befehl');
  fixture.componentRef.setInput('copyLabel', 'Befehl kopieren');
  for (const [name, value] of Object.entries(inputs)) {
    fixture.componentRef.setInput(name, value);
  }
  fixture.detectChanges();
  return { fixture, el: fixture.nativeElement as HTMLElement };
}

describe('PhCodeBlock', () => {
  const originalClipboard = navigator.clipboard;

  afterEach(() => {
    Object.defineProperty(navigator, 'clipboard', {
      value: originalClipboard,
      configurable: true,
    });
  });

  it('renders a readonly textarea bound to the label, hint, rows and code', () => {
    const { el } = render({
      code: 'systemctl status nginx',
      label: 'Statusbefehl',
      hint: 'Als root ausführen',
      rows: 5,
    });
    const textarea = el.querySelector<HTMLTextAreaElement>('textarea');
    expect(textarea?.readOnly).toBe(true);
    expect(textarea?.value).toBe('systemctl status nginx');
    expect(textarea?.rows).toBe(5);
    expect(el.textContent).toContain('Statusbefehl');
    expect(el.textContent).toContain('Als root ausführen');
    expect(el.querySelector('button')?.textContent).toContain('Befehl kopieren');
  });

  it('selects all text when the textarea receives focus', () => {
    const { el } = render();
    const textarea = el.querySelector<HTMLTextAreaElement>('textarea')!;
    const select = vi.spyOn(textarea, 'select');
    textarea.dispatchEvent(new FocusEvent('focus'));
    expect(select).toHaveBeenCalledOnce();
  });

  it('copies the code to the clipboard and emits copied', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    });
    const { el, fixture } = render({ code: 'ls -la' });
    let copied = 0;
    fixture.componentInstance.copied.subscribe(() => copied++);

    el.querySelector<HTMLButtonElement>('button')!.click();
    await fixture.whenStable();
    fixture.detectChanges();

    expect(writeText).toHaveBeenCalledWith('ls -la');
    expect(copied).toBe(1);
    expect(el.querySelector<HTMLButtonElement>('button')!.disabled).toBe(false);
  });

  it('emits copyFailed when the clipboard rejects and resets loading state', async () => {
    const err = new Error('denied');
    const writeText = vi.fn().mockRejectedValue(err);
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText },
      configurable: true,
    });
    const { el, fixture } = render();
    const failures: unknown[] = [];
    fixture.componentInstance.copyFailed.subscribe((e) => failures.push(e));

    el.querySelector<HTMLButtonElement>('button')!.click();
    await fixture.whenStable();
    fixture.detectChanges();

    expect(failures).toEqual([err]);
    expect(el.querySelector<HTMLButtonElement>('button')!.disabled).toBe(false);
  });
});
