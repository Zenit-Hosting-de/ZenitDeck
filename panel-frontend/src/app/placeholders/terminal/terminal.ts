import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  ElementRef,
  afterNextRender,
  afterRenderEffect,
  booleanAttribute,
  computed,
  effect,
  inject,
  input,
  numberAttribute,
  output,
  signal,
  viewChild,
} from '@angular/core';
import { ZButton, ZInput } from 'zenit-ui';
import { TerminalScreen, cellsThatFit, keyToSequence } from './terminal-screen';

/** Size of the terminal in character cells. */
export interface TerminalSize {
  readonly cols: number;
  readonly rows: number;
}

/** Slack in pixels below which the view still counts as "at the end". */
const BOTTOM_SLACK_PX = 4;
/** Number of characters of the measuring probe. */
const PROBE_CHARS = 10;

/**
 * PLACEHOLDER for a zenit-ui terminal, which the library does not offer yet
 * (requested in docs/zenit-ui-requests.md, "Terminal"). zenit-ui allows no
 * third-party rendering inside a placeholder ("Platzhalter bauen
 * ausschließlich auf zenit-ui-Bausteinen auf"), so this is no xterm.js but a
 * monospace text area with an input line:
 *
 * - The screen is a focusable `role="log"` region (live announcements off).
 *   While it has the focus every key goes to the shell as terminal bytes
 *   (Enter, Backspace, arrows, Ctrl+C, Ctrl+D, Tab ...); paste sends the
 *   clipboard text. Ctrl+Shift and Meta combinations stay with the browser,
 *   so copying works with Ctrl+Shift+C.
 * - The input line below sends a whole line plus Enter, for screen reader
 *   users and for typing without raw key capture. Hidden with `readonly`.
 * - Output is a line buffer ({@link TerminalScreen}): colours and cursor
 *   addressing are dropped, so full-screen programs do not render properly.
 *
 * Stable API (the later `z-terminal` keeps it, only the import changes):
 * `write(data)`, `clear()`, `focus()`, `dispose()`, `measure()`, outputs
 * `typed` (input as string, xterm's `onData`) and `resized` ({cols, rows},
 * debounced, xterm's `onResize`). Styled with tokens only.
 */
@Component({
  selector: 'app-ph-terminal',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZButton, ZInput],
  host: { class: 'ph-term' },
  template: `
    <div
      #screen
      class="ph-term__screen"
      role="log"
      aria-live="off"
      tabindex="0"
      data-testid="terminal-screen"
      [attr.aria-label]="label()"
      [attr.aria-describedby]="readonly() ? null : hintId"
      [class.ph-term__screen--readonly]="readonly()"
      (keydown)="onKey($event)"
      (paste)="onPaste($event)"
      (scroll)="onScroll()"
    >
      <pre
        class="ph-term__pre mono-sm"
        data-testid="terminal-output">{{ view().before }}{{ view().lineStart }}<span
          class="ph-term__cursor"
          [class.ph-term__cursor--hidden]="readonly()"
          >{{ view().cursorChar }}</span
        >{{ view().lineEnd }}</pre>
      <span #probe class="ph-term__probe mono-sm" aria-hidden="true">{{ probeText }}</span>
    </div>
    @if (!readonly()) {
      <p class="caption z-subtle" [id]="hintId">{{ keyboardHint() }}</p>
      <form class="ph-term__line" (submit)="sendLine($event)">
        <input
          #line
          zInput
          mono
          type="text"
          autocomplete="off"
          autocapitalize="off"
          spellcheck="false"
          data-testid="terminal-line"
          [attr.aria-label]="inputLabel()"
          [disabled]="disabled()"
        />
        <button zBtn="secondary" type="submit" [disabled]="disabled()">{{ sendLabel() }}</button>
      </form>
    }
  `,
  styles: `
    :host {
      display: grid;
      gap: var(--space-2);
      min-inline-size: 0;
    }
    .ph-term__screen {
      block-size: var(--ph-terminal-height, calc(var(--space-9) * 8));
      overflow-y: auto;
      overflow-x: hidden;
      padding: var(--space-2) var(--space-3);
      background: var(--bg);
      border: 1px solid var(--border-control);
      border-radius: var(--radius-md);
      position: relative;
      cursor: text;
    }
    .ph-term__screen:focus-visible {
      outline: 2px solid var(--focus);
      outline-offset: 2px;
    }
    .ph-term__screen--readonly {
      cursor: default;
      border-color: var(--border);
    }
    .ph-term__pre {
      margin: 0;
      white-space: pre-wrap;
      overflow-wrap: anywhere;
      color: var(--text);
      font-variant-numeric: tabular-nums;
    }
    .ph-term__cursor {
      outline: 1px solid var(--text-muted);
    }
    .ph-term__screen:focus .ph-term__cursor {
      background: var(--text);
      color: var(--bg);
      outline: none;
    }
    .ph-term__cursor--hidden,
    .ph-term__screen:focus .ph-term__cursor--hidden {
      background: none;
      color: inherit;
      outline: none;
    }
    .ph-term__probe {
      position: absolute;
      visibility: hidden;
      white-space: pre;
      inset-block-start: 0;
      inset-inline-start: 0;
    }
    .ph-term__line {
      display: grid;
      grid-template-columns: minmax(0, 1fr) auto;
      gap: var(--space-2);
    }
  `,
})
export class PhTerminal {
  /** Accessible name of the screen region. */
  readonly label = input.required<string>();
  /** Accessible name of the input line. */
  readonly inputLabel = input('');
  /** Caption of the button that sends the input line. */
  readonly sendLabel = input('');
  /** Short hint how the keyboard works, linked to the screen. */
  readonly keyboardHint = input('');
  /** Read-only view (replay): no key capture, no input line, no cursor. */
  readonly readonly = input(false, { transform: booleanAttribute });
  /** Locks key capture and input line, for instance while not connected. */
  readonly disabled = input(false, { transform: booleanAttribute });
  /** Lines kept; older ones fall out. */
  readonly scrollback = input(5000, { transform: numberAttribute });
  /** Delay after the last size change before `resized` fires, in milliseconds. */
  readonly resizeDebounceMs = input(150, { transform: numberAttribute });
  /** Upper bound of columns and rows. */
  readonly maxSize = input(1000, { transform: numberAttribute });

  /** Input of the user as terminal bytes (UTF-8 string); xterm's `onData`. */
  readonly typed = output<string>();
  /** New size in cells after the area changed size (debounced); xterm's `onResize`. */
  readonly resized = output<TerminalSize>();

  protected readonly hintId = `ph-term-hint-${nextId++}`;
  protected readonly probeText = 'W'.repeat(PROBE_CHARS);

  private readonly screenRef = viewChild.required<ElementRef<HTMLElement>>('screen');
  private readonly probeRef = viewChild.required<ElementRef<HTMLElement>>('probe');
  private readonly lineRef = viewChild<ElementRef<HTMLInputElement>>('line');

  private readonly screen = new TerminalScreen();
  private readonly version = signal(0);
  private decoder = new TextDecoder();
  private follow = true;
  private disposed = false;
  private observer: ResizeObserver | undefined;
  private resizeTimer: ReturnType<typeof setTimeout> | undefined;
  private frameId: number | undefined;
  private lastSize: TerminalSize | undefined;

  protected readonly view = computed(() => {
    this.version();
    const snap = this.screen.snapshot();
    return {
      before: snap.before.length > 0 ? `${snap.before.join('\n')}\n` : '',
      lineStart: snap.lineStart,
      cursorChar: snap.cursorChar,
      lineEnd: snap.lineEnd,
    };
  });

  constructor() {
    effect(() => this.screen.setMaxLines(this.scrollback()));
    afterRenderEffect({
      write: () => {
        this.version();
        if (this.follow) {
          const el = this.screenRef().nativeElement;
          el.scrollTop = el.scrollHeight;
        }
      },
    });
    afterNextRender(() => this.observe());
    inject(DestroyRef).onDestroy(() => {
      this.disposed = true;
      this.stopObserving();
    });
  }

  /** Writes PTY output (raw bytes or text) to the screen. */
  write(data: string | Uint8Array): void {
    if (this.disposed) {
      return;
    }
    const text = typeof data === 'string' ? data : this.decoder.decode(data, { stream: true });
    if (text.length === 0) {
      return;
    }
    this.screen.write(text);
    this.scheduleRender();
  }

  /** Empties the screen. */
  clear(): void {
    this.cancelRender();
    this.screen.reset();
    this.decoder = new TextDecoder();
    this.follow = true;
    this.version.update((v) => v + 1);
  }

  /** Moves the focus into the screen, so keys go to the shell. */
  focus(): void {
    this.screenRef().nativeElement.focus();
  }

  /** Current size in cells, or `undefined` while the area cannot be measured. */
  measure(): TerminalSize | undefined {
    const el = this.screenRef().nativeElement;
    const probe = this.probeRef().nativeElement.getBoundingClientRect();
    const style = getComputedStyle(el);
    const padX = parseFloat(style.paddingLeft || '0') + parseFloat(style.paddingRight || '0');
    const padY = parseFloat(style.paddingTop || '0') + parseFloat(style.paddingBottom || '0');
    const cols = cellsThatFit(el.clientWidth - padX, probe.width / PROBE_CHARS, this.maxSize());
    const rows = cellsThatFit(el.clientHeight - padY, probe.height, this.maxSize());
    return cols > 0 && rows > 0 ? { cols, rows } : undefined;
  }

  /** Stops observing the size, empties the screen and ignores later writes. */
  dispose(): void {
    this.disposed = true;
    this.stopObserving();
    this.screen.reset();
    this.version.update((v) => v + 1);
  }

  protected onKey(event: KeyboardEvent): void {
    if (this.readonly() || this.disabled() || event.isComposing) {
      return;
    }
    const seq = keyToSequence(event);
    if (seq === undefined) {
      return;
    }
    event.preventDefault();
    this.typed.emit(seq);
  }

  protected onPaste(event: ClipboardEvent): void {
    if (this.readonly() || this.disabled()) {
      return;
    }
    const text = event.clipboardData?.getData('text/plain') ?? '';
    event.preventDefault();
    if (text) {
      this.typed.emit(text.replace(/\r?\n/g, '\r'));
    }
  }

  protected onScroll(): void {
    const el = this.screenRef().nativeElement;
    this.follow = el.scrollHeight - el.scrollTop - el.clientHeight <= BOTTOM_SLACK_PX;
  }

  protected sendLine(event: Event): void {
    event.preventDefault();
    const line = this.lineRef()?.nativeElement;
    if (!line || this.disabled()) {
      return;
    }
    this.typed.emit(`${line.value}\r`);
    line.value = '';
  }

  private observe(): void {
    if (this.disposed || typeof ResizeObserver === 'undefined') {
      return;
    }
    this.observer = new ResizeObserver(() => this.scheduleResize());
    this.observer.observe(this.screenRef().nativeElement);
  }

  private scheduleResize(): void {
    clearTimeout(this.resizeTimer);
    this.resizeTimer = setTimeout(() => {
      const size = this.measure();
      if (!size || this.disposed) {
        return;
      }
      if (this.lastSize?.cols === size.cols && this.lastSize.rows === size.rows) {
        return;
      }
      this.lastSize = size;
      this.resized.emit(size);
    }, this.resizeDebounceMs());
  }

  private scheduleRender(): void {
    if (this.frameId !== undefined) {
      return;
    }
    if (typeof requestAnimationFrame !== 'function') {
      this.version.update((v) => v + 1);
      return;
    }
    this.frameId = requestAnimationFrame(() => {
      this.frameId = undefined;
      if (!this.disposed) {
        this.version.update((v) => v + 1);
      }
    });
  }

  private cancelRender(): void {
    if (this.frameId !== undefined) {
      if (typeof cancelAnimationFrame === 'function') {
        cancelAnimationFrame(this.frameId);
      }
      this.frameId = undefined;
    }
  }

  private stopObserving(): void {
    this.observer?.disconnect();
    this.observer = undefined;
    clearTimeout(this.resizeTimer);
    this.cancelRender();
  }
}

let nextId = 0;
