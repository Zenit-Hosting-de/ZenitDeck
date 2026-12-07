import {
  AsciicastFormatError,
  AsciicastPlayer,
  formatClock,
  parseAsciicast,
  parseResize,
  type PlayerClock,
} from './asciicast';
import { TEST_CAST } from './testing';

/** Clock that runs timers only when told to. */
function manualClock() {
  const timers: { fn: () => void; ms: number; id: number }[] = [];
  let nextId = 1;
  const clock: PlayerClock = {
    setTimeout: (fn, ms) => {
      const id = nextId++;
      timers.push({ fn, ms, id });
      return id;
    },
    clearTimeout: (h) => {
      const i = timers.findIndex((t) => t.id === h);
      if (i >= 0) {
        timers.splice(i, 1);
      }
    },
  };
  return {
    clock,
    timers,
    /** Runs the oldest pending timer and returns its delay. */
    tick(): number {
      const t = timers.shift();
      if (!t) {
        throw new Error('no timer pending');
      }
      t.fn();
      return t.ms;
    },
  };
}

describe('parseAsciicast', () => {
  it('parses header and events', () => {
    const cast = parseAsciicast(TEST_CAST);
    expect(cast.header).toMatchObject({ version: 2, width: 80, height: 24 });
    expect(cast.events.map((e) => e.code)).toEqual(['o', 'i', 'o', 'o', 'r', 'm']);
    expect(cast.duration).toBe(10.5);
    expect(cast.skipped).toBe(0);
  });

  it.each([
    { name: 'empty', text: '' },
    { name: 'no JSON', text: 'hello' },
    { name: 'version 1', text: '{"version":1,"width":80,"height":24}' },
    { name: 'array header', text: '[0.1,"o","x"]' },
    { name: 'zero width', text: '{"version":2,"width":0,"height":24}' },
  ])('rejects $name', ({ text }) => {
    expect(() => parseAsciicast(text)).toThrow(AsciicastFormatError);
  });

  it('skips broken lines and keeps time monotonic', () => {
    const text = [
      '{"version":2,"width":80,"height":24}',
      '[1.0,"o","a"]',
      '[0.5,"o","b"]',
      '{"not":"an event"}',
      '[2.0,"o"]',
      '[2.5,"o","trunc',
    ].join('\n');
    const cast = parseAsciicast(text);
    expect(cast.events).toEqual([
      { time: 1, code: 'o', data: 'a' },
      { time: 1, code: 'o', data: 'b' },
    ]);
    expect(cast.skipped).toBe(3);
  });
});

describe('parseResize', () => {
  it.each([
    { data: '120x40', want: { cols: 120, rows: 40 } },
    { data: ' 80x24 ', want: { cols: 80, rows: 24 } },
    { data: '80*24', want: undefined },
    { data: 'x', want: undefined },
  ])('$data', ({ data, want }) => {
    expect(parseResize(data)).toEqual(want);
  });
});

describe('formatClock', () => {
  it.each([
    { s: 0, want: '0:00' },
    { s: 5.9, want: '0:05' },
    { s: 65, want: '1:05' },
    { s: 3600 + 62, want: '1:01:02' },
    { s: -3, want: '0:00' },
  ])('$s s -> $want', ({ s, want }) => {
    expect(formatClock(s)).toBe(want);
  });
});

describe('AsciicastPlayer', () => {
  function setup(maxIdleSeconds = 0) {
    const out: string[] = [];
    const sink = {
      output: (d: string) => out.push(d),
      reset: vi.fn(),
      resize: vi.fn(),
      marker: vi.fn(),
    };
    const manual = manualClock();
    const player = new AsciicastPlayer(
      parseAsciicast(TEST_CAST),
      sink,
      { maxIdleSeconds },
      manual.clock,
    );
    return { player, sink, out, ...manual };
  }

  it('plays output in order with the recorded gaps, skipping input', () => {
    const { player, out, tick, sink } = setup();
    player.play();
    expect(sink.reset).toHaveBeenCalledTimes(1);
    const delays = [tick(), tick(), tick(), tick(), tick(), tick()];
    expect(delays.map((d) => Math.round(d))).toEqual([500, 500, 100, 100, 8800, 500]);
    expect(out).toEqual(['root@web-01:~# ', 'ls\r\n', 'file.txt\r\n']);
    expect(sink.resize).toHaveBeenCalledWith(100, 30);
    expect(sink.marker).toHaveBeenCalledWith('session ended: exit');
    expect(player.finished()).toBe(true);
    expect(player.playing()).toBe(false);
    expect(player.position()).toBe(10.5);
  });

  it('caps idle time and applies the speed', () => {
    const { player, tick } = setup(2);
    player.setSpeed(4);
    player.play();
    const delays = [tick(), tick(), tick(), tick(), tick()];
    expect(delays.map((d) => Math.round(d))).toEqual([125, 125, 25, 25, 500]);
  });

  it('pauses, resumes and restarts', () => {
    const { player, tick, timers, out, sink } = setup();
    player.play();
    tick();
    player.pause();
    expect(timers).toHaveLength(0);
    expect(player.playing()).toBe(false);
    player.play();
    expect(sink.reset).toHaveBeenCalledTimes(1);
    tick();
    tick();
    expect(out).toEqual(['root@web-01:~# ', 'ls\r\n']);
    player.restart();
    expect(sink.reset).toHaveBeenCalledTimes(2);
    expect(player.position()).toBe(0);
    expect(timers).toHaveLength(0);
  });

  it('starts over after the end', () => {
    const { player, tick, sink } = setup();
    player.play();
    for (let i = 0; i < 6; i++) {
      tick();
    }
    player.play();
    expect(sink.reset).toHaveBeenCalledTimes(2);
    expect(player.playing()).toBe(true);
  });

  it.each([0, -1, NaN, Infinity])('ignores speed %s', (factor) => {
    const { player } = setup();
    player.setSpeed(factor);
    expect(player.speed()).toBe(1);
  });
});
