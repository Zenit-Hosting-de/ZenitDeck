import { signal } from '@angular/core';

/** Header line of an asciicast v2 file. */
export interface AsciicastHeader {
  readonly version: 2;
  readonly width: number;
  readonly height: number;
  /** Unix time of the start in seconds, if recorded. */
  readonly timestamp?: number;
  readonly title?: string;
  readonly env?: Readonly<Record<string, string>>;
}

/** One event: time in seconds since the start, code ("o", "i", "r", "m") and data. */
export interface AsciicastEvent {
  readonly time: number;
  readonly code: string;
  readonly data: string;
}

/** A parsed recording. */
export interface Asciicast {
  readonly header: AsciicastHeader;
  /** Events in time order. */
  readonly events: readonly AsciicastEvent[];
  /** Lines that were no valid event and were skipped. */
  readonly skipped: number;
  /** Time of the last event in seconds. */
  readonly duration: number;
}

/** Thrown by {@link parseAsciicast} when the header is missing or no asciicast v2. */
export class AsciicastFormatError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'AsciicastFormatError';
  }
}

/**
 * Parses an asciicast v2 document (newline-delimited JSON: header object,
 * then `[time, code, data]` arrays). Invalid event lines are counted and
 * skipped, so a recording cut off in the middle of a line still plays.
 * Event times that go backwards are raised to the previous time.
 */
export function parseAsciicast(text: string): Asciicast {
  const lines = text.split('\n');
  let index = 0;
  while (index < lines.length && lines[index].trim() === '') {
    index++;
  }
  let header: unknown;
  try {
    header = JSON.parse(lines[index] ?? '');
  } catch {
    throw new AsciicastFormatError('missing header');
  }
  if (!isHeader(header)) {
    throw new AsciicastFormatError('not an asciicast v2 header');
  }
  const events: AsciicastEvent[] = [];
  let skipped = 0;
  let last = 0;
  for (const line of lines.slice(index + 1)) {
    if (line.trim() === '') {
      continue;
    }
    let raw: unknown;
    try {
      raw = JSON.parse(line);
    } catch {
      skipped++;
      continue;
    }
    if (
      !Array.isArray(raw) ||
      raw.length < 3 ||
      typeof raw[0] !== 'number' ||
      !Number.isFinite(raw[0]) ||
      typeof raw[1] !== 'string' ||
      typeof raw[2] !== 'string'
    ) {
      skipped++;
      continue;
    }
    last = Math.max(last, raw[0]);
    events.push({ time: last, code: raw[1], data: raw[2] });
  }
  return { header, events, skipped, duration: last };
}

function isHeader(v: unknown): v is AsciicastHeader {
  if (typeof v !== 'object' || v === null || Array.isArray(v)) {
    return false;
  }
  const h = v as Record<string, unknown>;
  return (
    h['version'] === 2 &&
    typeof h['width'] === 'number' &&
    typeof h['height'] === 'number' &&
    h['width'] > 0 &&
    h['height'] > 0
  );
}

/** Parses the data of an "r" event ("120x40"). */
export function parseResize(data: string): { cols: number; rows: number } | undefined {
  const m = /^(\d{1,4})x(\d{1,4})$/.exec(data.trim());
  if (!m) {
    return undefined;
  }
  return { cols: Number(m[1]), rows: Number(m[2]) };
}

/** Timer functions of the player; tests pass fakes. */
export interface PlayerClock {
  setTimeout(fn: () => void, ms: number): unknown;
  clearTimeout(handle: unknown): void;
}

/** What the player reports while playing. */
export interface PlayerSink {
  /** Output data ("o" events), in order. */
  output(data: string): void;
  /** The screen has to be cleared (before playing from the start). */
  reset(): void;
  /** A resize event ("r"). */
  resize?(cols: number, rows: number): void;
  /** A marker event ("m"). */
  marker?(text: string): void;
}

/** Options of {@link AsciicastPlayer}. */
export interface PlayerOptions {
  /** Pauses longer than this are shortened to it, in seconds; 0 keeps them. */
  readonly maxIdleSeconds: number;
}

const defaultClock: PlayerClock = {
  setTimeout: (fn, ms) => setTimeout(fn, ms),
  clearTimeout: (h) => clearTimeout(h as ReturnType<typeof setTimeout>),
};

/**
 * Plays an {@link Asciicast} into a {@link PlayerSink}: one timer per
 * event, delay = gap to the previous event (capped by `maxIdleSeconds`)
 * divided by the speed. Input events ("i") are skipped: the echo of the
 * shell is part of the output already.
 *
 * `position` is the recording time of the last played event in seconds.
 */
export class AsciicastPlayer {
  private readonly playingSignal = signal(false);
  private readonly positionSignal = signal(0);
  private readonly finishedSignal = signal(false);
  private readonly speedSignal = signal(1);

  /** True while playing. */
  readonly playing = this.playingSignal.asReadonly();
  /** Recording time of the last played event, in seconds. */
  readonly position = this.positionSignal.asReadonly();
  /** True after the last event was played. */
  readonly finished = this.finishedSignal.asReadonly();
  /** Playback speed factor. */
  readonly speed = this.speedSignal.asReadonly();

  private next = 0;
  private timer: unknown;

  constructor(
    private readonly cast: Asciicast,
    private readonly sink: PlayerSink,
    private readonly options: PlayerOptions,
    private readonly clock: PlayerClock = defaultClock,
  ) {}

  /** Starts or resumes playback; after the end it starts from the beginning. */
  play(): void {
    if (this.playingSignal()) {
      return;
    }
    if (this.finishedSignal() || this.next === 0) {
      this.rewind();
    }
    this.playingSignal.set(true);
    this.schedule();
  }

  /** Pauses after the current event. */
  pause(): void {
    this.playingSignal.set(false);
    this.cancel();
  }

  /** Back to the start (paused, screen cleared). */
  restart(): void {
    this.pause();
    this.rewind();
  }

  /** Changes the speed factor (> 0); takes effect from the next event. */
  setSpeed(factor: number): void {
    if (!(factor > 0) || !Number.isFinite(factor)) {
      return;
    }
    this.speedSignal.set(factor);
    if (this.playingSignal()) {
      this.cancel();
      this.schedule();
    }
  }

  /** Stops all timers. */
  dispose(): void {
    this.pause();
  }

  private rewind(): void {
    this.next = 0;
    this.positionSignal.set(0);
    this.finishedSignal.set(false);
    this.sink.reset();
  }

  private schedule(): void {
    const events = this.cast.events;
    if (this.next >= events.length) {
      this.playingSignal.set(false);
      this.finishedSignal.set(true);
      return;
    }
    const prev = this.next === 0 ? 0 : events[this.next - 1].time;
    let gap = Math.max(0, events[this.next].time - prev);
    if (this.options.maxIdleSeconds > 0) {
      gap = Math.min(gap, this.options.maxIdleSeconds);
    }
    this.timer = this.clock.setTimeout(
      () => {
        this.timer = undefined;
        this.step();
      },
      (gap * 1000) / this.speedSignal(),
    );
  }

  private step(): void {
    if (!this.playingSignal()) {
      return;
    }
    const ev = this.cast.events[this.next++];
    this.positionSignal.set(ev.time);
    switch (ev.code) {
      case 'o':
        this.sink.output(ev.data);
        break;
      case 'r': {
        const size = parseResize(ev.data);
        if (size) {
          this.sink.resize?.(size.cols, size.rows);
        }
        break;
      }
      case 'm':
        this.sink.marker?.(ev.data);
        break;
      default:
        break; // "i" and unknown codes
    }
    this.schedule();
  }

  private cancel(): void {
    if (this.timer !== undefined) {
      this.clock.clearTimeout(this.timer);
      this.timer = undefined;
    }
  }
}

/** Formats seconds as "m:ss" or "h:mm:ss". */
export function formatClock(totalSeconds: number): string {
  const s = Math.max(0, Math.floor(totalSeconds));
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const sec = String(s % 60).padStart(2, '0');
  return h > 0 ? `${h}:${String(m).padStart(2, '0')}:${sec}` : `${m}:${sec}`;
}
