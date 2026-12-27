import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { StepUp } from '../../shared/step-up/step-up';
import { TerminalReplayPage } from './replay-page';
import { RecordingTooLargeError, TerminalApi } from './terminal-api';
import { TEST_CAST } from './testing';
import { DEFAULT_TERMINAL_SETTINGS, TERMINAL_SETTINGS } from './terminal-settings';
import { TEXTE } from '../../i18n/texte';

async function render(
  getRecording: () => Promise<Uint8Array<ArrayBuffer>>,
  replaySpeeds?: readonly number[],
) {
  const mfa = { run: vi.fn((fn: () => Promise<unknown>) => fn()) };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: TerminalApi, useValue: { getRecording: vi.fn(getRecording) } },
      { provide: StepUp, useValue: mfa },
      ...(replaySpeeds
        ? [
            {
              provide: TERMINAL_SETTINGS,
              useValue: { ...DEFAULT_TERMINAL_SETTINGS, replaySpeeds },
            },
          ]
        : []),
    ],
  });
  const fixture = TestBed.createComponent(TerminalReplayPage);
  fixture.componentRef.setInput('sessionId', 'sess-1');
  fixture.detectChanges();
  await fixture.whenStable();
  fixture.detectChanges();
  const el = fixture.nativeElement as HTMLElement;
  return {
    fixture,
    el,
    mfa,
    text: (id: string) => el.querySelector(`[data-testid="${id}"]`)?.textContent ?? '',
  };
}

describe('TerminalReplayPage', () => {
  beforeAll(() => {
    URL.createObjectURL ??= () => 'blob:test';
    URL.revokeObjectURL ??= () => undefined;
  });

  it('loads through StepUp and plays the recording', async () => {
    const { fixture, el, mfa, text } = await render(() =>
      Promise.resolve(new TextEncoder().encode(TEST_CAST)),
    );
    expect(mfa.run).toHaveBeenCalledTimes(1);
    expect(text('replay-header')).toContain('80 × 24');
    expect(text('replay-header')).toContain('TERM xterm-256color');
    expect(text('replay-position')).toBe('0:00 von 0:10');

    vi.useFakeTimers();
    try {
      (el.querySelector('[data-testid="replay-toggle"]') as HTMLButtonElement).click();
      fixture.detectChanges();
      expect(text('replay-toggle')).toContain(TEXTE.terminal.wiedergabe.pausieren);
      vi.advanceTimersByTime(20_000);
      fixture.detectChanges();
      expect(text('terminal-output')).toContain('file.txt');
      expect(text('replay-position')).toContain(TEXTE.terminal.wiedergabe.fertig);
      expect(text('replay-marker')).toContain('session ended: exit');
    } finally {
      vi.useRealTimers();
    }
  });

  it('downloads the recording programmatically with delayed URL revocation', async () => {
    const createSpy = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:mock-cast');
    const revokeSpy = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => undefined);
    const clickSpy = vi
      .spyOn(HTMLAnchorElement.prototype, 'click')
      .mockImplementation(() => undefined);
    vi.useFakeTimers();
    try {
      const { el } = await render(() => Promise.resolve(new TextEncoder().encode(TEST_CAST)));
      expect(el.querySelector('a[href^="blob:"], a[href^="unsafe:"]')).toBeNull();
      expect(createSpy).not.toHaveBeenCalled();

      let captured: { href: string; download: string; rel: string } | undefined;
      clickSpy.mockImplementation(function (this: HTMLAnchorElement) {
        captured = { href: this.href, download: this.download, rel: this.rel };
      });

      const btn = el.querySelector<HTMLButtonElement>('[data-testid="replay-download"]');
      expect(btn).not.toBeNull();
      btn!.click();

      expect(createSpy).toHaveBeenCalledTimes(1);
      const createdBlob = createSpy.mock.calls[0][0] as Blob;
      expect(createdBlob.type).toBe('application/x-asciicast');
      expect(captured).toEqual({
        href: 'blob:mock-cast',
        download: 'terminal-sess-1.cast',
        rel: 'noopener',
      });
      expect(document.body.querySelector('a[download="terminal-sess-1.cast"]')).toBeNull();
      expect(revokeSpy).not.toHaveBeenCalled();

      vi.advanceTimersByTime(59_999);
      expect(revokeSpy).not.toHaveBeenCalled();
      vi.advanceTimersByTime(1);
      expect(revokeSpy).toHaveBeenCalledWith('blob:mock-cast');
    } finally {
      vi.useRealTimers();
      vi.restoreAllMocks();
    }
  });

  it.each([
    {
      name: 'invalid format',
      load: () => Promise.resolve(new TextEncoder().encode('garbage')),
      want: TEXTE.terminal.wiedergabe.formatFehler,
    },
    {
      name: 'too large',
      load: () => Promise.reject(new RecordingTooLargeError(1024)),
      want: 'größer als 1 KiB',
    },
  ])('shows $name', async ({ load, want }) => {
    const { text } = await render(load);
    expect(text('replay-error')).toContain(want);
  });

  it('formats speed options using the cached locale number formatter', async () => {
    const { el } = await render(() => Promise.resolve(new TextEncoder().encode(TEST_CAST)));
    const labels = [...el.querySelectorAll('z-segment button')].map((b) => b.textContent?.trim());
    expect(labels).toEqual(['1×', '2×', '4×', '8×']);

    TestBed.resetTestingModule();
    const fractional = await render(
      () => Promise.resolve(new TextEncoder().encode(TEST_CAST)),
      [0.5, 1, 1.25, 2],
    );
    const fractionalLabels = [...fractional.el.querySelectorAll('z-segment button')].map((b) =>
      b.textContent?.trim(),
    );
    expect(fractionalLabels).toEqual(['0,5×', '1×', '1,25×', '2×']);
  });
});
