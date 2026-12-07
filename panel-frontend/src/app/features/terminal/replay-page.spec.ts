import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { StepUp } from '../../shared/step-up/step-up';
import { TerminalReplayPage } from './replay-page';
import { RecordingTooLargeError, TerminalApi } from './terminal-api';
import { TEST_CAST } from './testing';
import { TEXTE } from '../../i18n/texte';

async function render(getRecording: () => Promise<Uint8Array<ArrayBuffer>>) {
  const mfa = { run: vi.fn((fn: () => Promise<unknown>) => fn()) };
  TestBed.configureTestingModule({
    providers: [
      provideRouter([]),
      { provide: TerminalApi, useValue: { getRecording: vi.fn(getRecording) } },
      { provide: StepUp, useValue: mfa },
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
});
