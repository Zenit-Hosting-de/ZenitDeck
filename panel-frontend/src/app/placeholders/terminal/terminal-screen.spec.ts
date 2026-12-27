import { TerminalScreen, cellsThatFit, keyToSequence } from './terminal-screen';

describe('TerminalScreen', () => {
  it.each([
    { name: 'plain text', input: 'hello', want: 'hello' },
    { name: 'CRLF lines', input: 'a\r\nb\r\n', want: 'a\nb\n' },
    { name: 'LF alone starts a line at column 0', input: 'ab\ncd', want: 'ab\ncd' },
    { name: 'CR overwrites', input: 'abcdef\rXY', want: 'XYcdef' },
    { name: 'backspace and overwrite', input: 'abc\b\bX', want: 'aXc' },
    { name: 'shell erase: BS space BS', input: 'abc\b \b', want: 'ab ' },
    { name: 'tab to column 8', input: 'a\tb', want: 'a       b' },
    { name: 'SGR colours dropped', input: '\x1b[1;32mok\x1b[0m', want: 'ok' },
    { name: 'OSC title with BEL dropped', input: '\x1b]0;root@web\x07$ ', want: '$ ' },
    { name: 'OSC title with ST dropped', input: '\x1b]2;t\x1b\\x', want: 'x' },
    { name: 'charset selection dropped', input: '\x1b(Bok', want: 'ok' },
    { name: 'private modes dropped', input: '\x1b[?2004hprompt', want: 'prompt' },
    { name: 'erase to end of line', input: 'abcdef\r\x1b[3C\x1b[K', want: 'abc' },
    { name: 'erase whole line', input: 'abcdef\x1b[2K', want: '' },
    { name: 'cursor back then type', input: 'abcd\x1b[2DX', want: 'abXd' },
    { name: 'delete characters', input: 'abcdef\r\x1b[1C\x1b[2P', want: 'adef' },
    { name: 'clear screen', input: 'old\r\nlines\x1b[2J\x1b[Hnew', want: 'new' },
    { name: 'BEL and other controls ignored', input: 'a\x07\x00b', want: 'ab' },
    { name: 'umlauts and emoji', input: 'Grüße 👋', want: 'Grüße 👋' },
    { name: 'sequence split over writes', input: ['\x1b[3', '1mred'], want: 'red' },
  ])('$name', ({ input, want }) => {
    const screen = new TerminalScreen();
    for (const part of Array.isArray(input) ? input : [input]) {
      screen.write(part);
    }
    expect(screen.text()).toBe(want);
  });

  it('caps the number of lines', () => {
    const screen = new TerminalScreen(3);
    screen.write('1\n2\n3\n4\n5');
    expect(screen.text()).toBe('3\n4\n5');
    screen.setMaxLines(2);
    expect(screen.lineCount).toBe(2);
  });

  it('splits the cursor line for rendering', () => {
    const screen = new TerminalScreen();
    screen.write('first\r\n$ abc\b\b');
    expect(screen.snapshot()).toEqual({
      before: ['first'],
      lineStart: '$ a',
      cursorChar: 'b',
      lineEnd: 'c',
    });
    screen.write('\x1b[5C');
    expect(screen.snapshot().cursorChar).toBe(' ');
  });

  it('resets', () => {
    const screen = new TerminalScreen();
    screen.write('abc\x1b[');
    screen.reset();
    screen.write('x');
    expect(screen.text()).toBe('x');
  });

  it('clamps extreme CSI parameters, repeated moves, malformed params and tabs', () => {
    const screen = new TerminalScreen();
    screen.write('\x1b[999999999G');
    const afterG = screen.snapshot();
    expect(afterG.lineStart.length).toBeLessThanOrEqual(4096);
    expect(afterG.lineStart.length).toBe(4095);

    screen.write('\x1b[999999999Cx');
    expect(screen.snapshot().lineStart.length).toBeLessThanOrEqual(4097);

    screen.reset();
    for (let i = 0; i < 10; i++) {
      screen.write('\x1b[4096C');
    }
    expect(screen.snapshot().lineStart.length).toBeLessThanOrEqual(4096);

    screen.write('\x1b[999999999D\x1b[999999999P\x1b[999999999K\x1b[999999999J');
    screen.write('\x1b[999999999;999999999H\x1b[999999999f\x1b[999999999b');
    screen.write('\x1b[-5C\x1b[?999999999G');
    expect(screen.snapshot().lineStart.length).toBe(0);
    screen.write('\x1b[1e99G');
    expect(screen.text()).toBe('99G');

    screen.reset();
    screen.write('\t'.repeat(1000));
    expect(screen.snapshot().lineStart.length).toBe(4096);
  });
});

describe('keyToSequence', () => {
  const key = (
    k: string,
    mods: Partial<{ ctrlKey: boolean; altKey: boolean; shiftKey: boolean; metaKey: boolean }> = {},
  ) => ({
    key: k,
    ctrlKey: false,
    altKey: false,
    shiftKey: false,
    metaKey: false,
    ...mods,
  });

  it.each([
    { name: 'letter', ev: key('a'), want: 'a' },
    { name: 'shifted letter', ev: key('A', { shiftKey: true }), want: 'A' },
    { name: 'umlaut', ev: key('ä'), want: 'ä' },
    { name: 'Enter', ev: key('Enter'), want: '\r' },
    { name: 'Backspace', ev: key('Backspace'), want: '\x7f' },
    { name: 'Tab', ev: key('Tab'), want: '\t' },
    {
      name: 'Shift+Tab stays with the browser',
      ev: key('Tab', { shiftKey: true }),
      want: undefined,
    },
    { name: 'Escape', ev: key('Escape'), want: '\x1b' },
    { name: 'ArrowUp', ev: key('ArrowUp'), want: '\x1b[A' },
    { name: 'ArrowLeft', ev: key('ArrowLeft'), want: '\x1b[D' },
    { name: 'Delete', ev: key('Delete'), want: '\x1b[3~' },
    { name: 'F1', ev: key('F1'), want: '\x1bOP' },
    { name: 'Ctrl+C', ev: key('c', { ctrlKey: true }), want: '\x03' },
    { name: 'Ctrl+D', ev: key('d', { ctrlKey: true }), want: '\x04' },
    { name: 'Ctrl+[', ev: key('[', { ctrlKey: true }), want: '\x1b' },
    { name: 'Ctrl+Space', ev: key(' ', { ctrlKey: true }), want: '\x00' },
    { name: 'Alt+b', ev: key('b', { altKey: true }), want: '\x1bb' },
    { name: 'AltGr composes', ev: key('@', { ctrlKey: true, altKey: true }), want: '@' },
    {
      name: 'Ctrl+Shift+C copies',
      ev: key('C', { ctrlKey: true, shiftKey: true }),
      want: undefined,
    },
    { name: 'Meta combos stay', ev: key('v', { metaKey: true }), want: undefined },
    { name: 'lone modifier', ev: key('Shift', { shiftKey: true }), want: undefined },
    { name: 'dead key', ev: key('Dead'), want: undefined },
  ])('$name', ({ ev, want }) => {
    expect(keyToSequence(ev)).toBe(want);
  });
});

describe('cellsThatFit', () => {
  it.each([
    { available: 800, cell: 8, max: 1000, want: 100 },
    { available: 805, cell: 8, max: 1000, want: 100 },
    { available: 4, cell: 8, max: 1000, want: 1 },
    { available: 100000, cell: 8, max: 1000, want: 1000 },
    { available: 0, cell: 8, max: 1000, want: 0 },
    { available: 800, cell: 0, max: 1000, want: 0 },
    { available: NaN, cell: 8, max: 1000, want: 0 },
  ])('$available px / $cell px -> $want', ({ available, cell, max, want }) => {
    expect(cellsThatFit(available, cell, max)).toBe(want);
  });
});
