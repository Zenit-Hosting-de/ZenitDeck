/**
 * Line buffer of the {@link PhTerminal} placeholder: turns the byte stream of
 * a PTY into plain text lines. It is no terminal emulator; it understands
 * just enough for a shell prompt and line-oriented programs:
 *
 * - printable characters overwrite the cell under the cursor of the current line
 * - `\n` starts a new line, `\r` returns to the line start, `\b` steps back,
 *   `\t` jumps to the next multiple of 8
 * - CSI `K` (erase in line), `C`/`D` (cursor forward/back), `G` (column),
 *   `J` with 2 or 3 (clear screen) and `P` (delete characters); every other
 *   escape sequence (colours, cursor addressing, modes, OSC titles) is dropped
 *
 * Full-screen programs (vim, top) therefore render garbled; the zenit-ui
 * request asks for a real emulator.
 */

const ESC = 0x1b;
const BEL = 0x07;
const MAX_CSI_PARAM = 4096;
const MAX_COL = 4096;

type ParseState = 'ground' | 'esc' | 'escCharset' | 'csi' | 'osc' | 'oscEsc';

/** Snapshot of the buffer for rendering. */
export interface ScreenSnapshot {
  /** All lines except the cursor line, oldest first. */
  readonly before: readonly string[];
  /** Text of the cursor line left of the cursor. */
  readonly lineStart: string;
  /** Character under the cursor (a space at the line end). */
  readonly cursorChar: string;
  /** Text of the cursor line right of the cursor. */
  readonly lineEnd: string;
}

export class TerminalScreen {
  private lines: string[] = [''];
  private col = 0;
  private state: ParseState = 'ground';
  private params = '';

  /** @param maxLines lines kept; older ones fall out (at least 1). */
  constructor(private maxLines = 5000) {}

  /** Changes the line cap; trims at once. */
  setMaxLines(maxLines: number): void {
    this.maxLines = Math.max(1, Math.floor(maxLines));
    this.trim();
  }

  /** Clears the buffer and the parser state. */
  reset(): void {
    this.lines = [''];
    this.col = 0;
    this.state = 'ground';
    this.params = '';
  }

  /** Number of lines held. */
  get lineCount(): number {
    return this.lines.length;
  }

  /** Whole text, lines joined with `\n` (without cursor marking). */
  text(): string {
    return this.lines.join('\n');
  }

  /** Splits the buffer around the cursor for rendering. */
  snapshot(): ScreenSnapshot {
    const current = this.lines[this.lines.length - 1];
    const col = Math.min(this.col, Math.max(current.length, MAX_COL));
    const padded = current.length < col ? current.padEnd(col, ' ') : current;
    return {
      before: this.lines.slice(0, -1),
      lineStart: padded.slice(0, col),
      cursorChar: padded.charAt(col) || ' ',
      lineEnd: padded.slice(col + 1),
    };
  }

  /** Processes decoded text (already UTF-8 decoded). */
  write(text: string): void {
    for (const ch of text) {
      this.feed(ch);
    }
    this.trim();
  }

  private feed(ch: string): void {
    const code = ch.codePointAt(0) ?? 0;
    switch (this.state) {
      case 'ground':
        this.ground(ch, code);
        return;
      case 'esc':
        if (ch === '[') {
          this.state = 'csi';
          this.params = '';
        } else if (ch === ']') {
          this.state = 'osc';
        } else if ('()*+'.includes(ch)) {
          this.state = 'escCharset';
        } else {
          this.state = 'ground';
        }
        return;
      case 'escCharset':
        this.state = 'ground';
        return;
      case 'csi':
        if (code >= 0x40 && code <= 0x7e) {
          this.state = 'ground';
          this.csi(ch, this.params);
        } else if (this.params.length < 64) {
          this.params += ch;
        }
        return;
      case 'osc':
        if (code === BEL) {
          this.state = 'ground';
        } else if (code === ESC) {
          this.state = 'oscEsc';
        }
        return;
      case 'oscEsc':
        this.state = ch === '\\' ? 'ground' : 'osc';
        return;
    }
  }

  private ground(ch: string, code: number): void {
    if (code === ESC) {
      this.state = 'esc';
      return;
    }
    switch (ch) {
      case '\n':
        this.lines.push('');
        this.col = 0;
        return;
      case '\r':
        this.col = 0;
        return;
      case '\b':
        this.col = Math.max(0, this.col - 1);
        return;
      case '\t':
        this.col = Math.min(MAX_COL, (Math.floor(this.col / 8) + 1) * 8);
        return;
    }
    if (code < 0x20 || code === 0x7f || (code >= 0x80 && code < 0xa0)) {
      return; // other control characters, including BEL
    }
    this.put(ch);
  }

  private put(ch: string): void {
    const last = this.lines.length - 1;
    const current = this.lines[last];
    const col = Math.min(this.col, Math.max(current.length, MAX_COL));
    const line = current.length < col ? current.padEnd(col, ' ') : current;
    this.lines[last] = line.slice(0, col) + ch + line.slice(col + 1);
    this.col = col + 1;
  }

  private csi(final: string, params: string): void {
    if (!/^[0-9;]*$/.test(params)) {
      return; // private modes and malformed parameters are dropped
    }
    const nums = params
      .split(';')
      .map((p) => (p === '' ? NaN : Math.min(MAX_CSI_PARAM, Math.floor(Number(p)))));
    const n = (fallback: number) => (Number.isFinite(nums[0]) && nums[0] > 0 ? nums[0] : fallback);
    const last = this.lines.length - 1;
    const line = this.lines[last];
    switch (final) {
      case 'K': {
        const mode = Number.isFinite(nums[0]) ? nums[0] : 0;
        if (mode === 0) {
          this.lines[last] = line.slice(0, this.col);
        } else if (mode === 1) {
          this.lines[last] =
            ' '.repeat(Math.min(this.col + 1, line.length)) + line.slice(this.col + 1);
        } else if (mode === 2) {
          this.lines[last] = '';
        }
        return;
      }
      case 'C':
        this.col = Math.min(MAX_COL, this.col + n(1));
        return;
      case 'D':
        this.col = Math.max(0, this.col - n(1));
        return;
      case 'G':
        this.col = Math.min(MAX_COL, Math.max(0, n(1) - 1));
        return;
      case 'P': {
        const count = n(1);
        this.lines[last] = line.slice(0, this.col) + line.slice(this.col + count);
        return;
      }
      case 'J': {
        const mode = Number.isFinite(nums[0]) ? nums[0] : 0;
        if (mode === 2 || mode === 3) {
          this.lines = [''];
          this.col = 0;
        } else if (mode === 0) {
          this.lines[last] = line.slice(0, this.col);
        }
        return;
      }
      default:
        return; // colours, cursor addressing and the rest are dropped
    }
  }

  private trim(): void {
    if (this.lines.length > this.maxLines) {
      this.lines.splice(0, this.lines.length - this.maxLines);
    }
  }
}

/**
 * Maps a keyboard event to the bytes a terminal sends (xterm conventions,
 * normal cursor key mode). Returns `undefined` for keys the browser should
 * keep: Meta combinations, Ctrl+Shift shortcuts (copy), Shift+Tab (moves the
 * focus out of the terminal, so it is no keyboard trap) and lone modifiers.
 */
export function keyToSequence(e: {
  key: string;
  ctrlKey: boolean;
  altKey: boolean;
  shiftKey: boolean;
  metaKey: boolean;
}): string | undefined {
  if (e.metaKey || (e.ctrlKey && e.shiftKey)) {
    return undefined;
  }
  const special = SPECIAL_KEYS[e.key];
  if (special !== undefined) {
    if (e.key === 'Tab' && e.shiftKey) {
      return undefined; // Shift+Tab leaves the terminal (no keyboard trap)
    }
    return e.altKey ? `\x1b${special}` : special;
  }
  if (e.key.length !== 1 && [...e.key].length !== 1) {
    return undefined; // Shift, Control, Dead, Unidentified ...
  }
  if (e.ctrlKey && !e.altKey) {
    return controlChar(e.key);
  }
  if (e.altKey && !e.ctrlKey) {
    return `\x1b${e.key}`;
  }
  if (e.ctrlKey && e.altKey) {
    // AltGr on many layouts arrives as Ctrl+Alt with the composed character.
    return e.key;
  }
  return e.key;
}

const SPECIAL_KEYS: Record<string, string> = {
  Enter: '\r',
  Backspace: '\x7f',
  Tab: '\t',
  Escape: '\x1b',
  ArrowUp: '\x1b[A',
  ArrowDown: '\x1b[B',
  ArrowRight: '\x1b[C',
  ArrowLeft: '\x1b[D',
  Home: '\x1b[H',
  End: '\x1b[F',
  Insert: '\x1b[2~',
  Delete: '\x1b[3~',
  PageUp: '\x1b[5~',
  PageDown: '\x1b[6~',
  F1: '\x1bOP',
  F2: '\x1bOQ',
  F3: '\x1bOR',
  F4: '\x1bOS',
  F5: '\x1b[15~',
  F6: '\x1b[17~',
  F7: '\x1b[18~',
  F8: '\x1b[19~',
  F9: '\x1b[20~',
  F10: '\x1b[21~',
  F11: '\x1b[23~',
  F12: '\x1b[24~',
};

function controlChar(key: string): string | undefined {
  const lower = key.toLowerCase();
  if (lower >= 'a' && lower <= 'z') {
    return String.fromCharCode(lower.charCodeAt(0) - 96);
  }
  switch (key) {
    case ' ':
    case '@':
    case '2':
      return '\x00';
    case '[':
    case '3':
      return '\x1b';
    case '\\':
    case '4':
      return '\x1c';
    case ']':
    case '5':
      return '\x1d';
    case '^':
    case '6':
      return '\x1e';
    case '_':
    case '7':
    case '/':
      return '\x1f';
    case '?':
    case '8':
      return '\x7f';
    default:
      return undefined;
  }
}

/**
 * Number of whole character cells that fit into `available` pixels, clamped
 * to 1..`max`. Returns 0 when nothing can be measured (cell or area 0).
 */
export function cellsThatFit(available: number, cell: number, max: number): number {
  if (!(available > 0) || !(cell > 0)) {
    return 0;
  }
  return Math.min(max, Math.max(1, Math.floor(available / cell)));
}
