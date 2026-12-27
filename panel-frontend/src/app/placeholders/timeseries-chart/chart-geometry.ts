/** One value at one time. */
export interface ChartPoint {
  readonly time: Date;
  readonly value: number;
}

/** A named series of a chart. */
export interface ChartSeries {
  /** Name shown in the legend and the table, for example "Empfangen" or "/var". */
  readonly label: string;
  readonly points: readonly ChartPoint[];
}

/** The time window a chart covers. */
export interface ChartRange {
  readonly from: Date;
  readonly to: Date;
}

/** Drawing area inside the SVG viewBox. */
export interface PlotBox {
  readonly left: number;
  readonly top: number;
  readonly width: number;
  readonly height: number;
}

/**
 * Rounds `max` up to a "nice" axis maximum (1, 2, 2.5 or 5 times a power of
 * ten). Values at or below 0 give 1.
 */
export function niceCeil(max: number): number {
  if (!(max > 0) || !Number.isFinite(max)) {
    return 1;
  }
  const power = 10 ** Math.floor(Math.log10(max));
  for (const step of [1, 2, 2.5, 5, 10]) {
    if (step * power >= max) {
      return step * power;
    }
  }
  return 10 * power;
}

/**
 * Like {@link niceCeil}, but for byte values: rounds within the binary unit
 * the value is shown in, so 8 GiB becomes 10 GiB instead of 9,3 GiB.
 */
export function niceCeilBinary(max: number): number {
  if (!(max > 0) || !Number.isFinite(max)) {
    return 1;
  }
  const scale = 1024 ** Math.max(0, Math.floor(Math.log(max) / Math.log(1024)));
  return niceCeil(max / scale) * scale;
}

/** Median distance between consecutive points in milliseconds; 0 for fewer than two points. */
export function medianStep(points: readonly ChartPoint[]): number {
  const deltas: number[] = [];
  for (let i = 1; i < points.length; i++) {
    deltas.push(points[i].time.getTime() - points[i - 1].time.getTime());
  }
  if (deltas.length === 0) {
    return 0;
  }
  deltas.sort((a, b) => a - b);
  return deltas[Math.floor(deltas.length / 2)];
}

/**
 * SVG path data for one series. Points are mapped linearly from `range` and
 * `0..yMax` into `box`. A gap of more than `gapFactor` times the median step
 * (the agent was offline, buckets without data are omitted by the panel)
 * starts a new sub-path instead of bridging it with a line; a lonely point
 * becomes a zero-length segment that the round line cap shows as a dot.
 */
export function seriesPath(
  points: readonly ChartPoint[],
  range: ChartRange,
  yMax: number,
  box: PlotBox,
  gapFactor = 2.5,
): string {
  const from = range.from.getTime();
  const span = Math.max(1, range.to.getTime() - from);
  const limit = medianStep(points) * gapFactor;
  const x = (t: number) => box.left + ((t - from) / span) * box.width;
  const y = (v: number) => box.top + box.height - (Math.min(Math.max(v, 0), yMax) / yMax) * box.height;
  const parts: string[] = [];
  let segment: string[] = [];
  const flush = () => {
    if (segment.length === 1) {
      segment.push(segment[0].replace(/^M/, 'L'));
    }
    for (const cmd of segment) {
      parts.push(cmd);
    }
    segment = [];
  };
  let previous: number | undefined;
  for (const point of points) {
    const t = point.time.getTime();
    if (!Number.isFinite(point.value) || t < from || t > from + span) {
      continue;
    }
    if (previous !== undefined && limit > 0 && t - previous > limit) {
      flush();
    }
    segment.push(`${segment.length === 0 ? 'M' : 'L'}${round(x(t))},${round(y(point.value))}`);
    previous = t;
  }
  flush();
  return parts.join(' ');
}

/** `count` evenly spaced times from `range.from` to `range.to`, both included. */
export function timeTicks(range: ChartRange, count: number): Date[] {
  const from = range.from.getTime();
  const span = range.to.getTime() - from;
  const n = Math.max(2, count);
  return Array.from({ length: n }, (_, i) => new Date(from + (span * i) / (n - 1)));
}

/** Last, mean and maximum of a series; `undefined` without finite points. */
export function seriesStats(points: readonly ChartPoint[]): { last: number; mean: number; max: number } | undefined {
  let count = 0;
  let sum = 0;
  let last = 0;
  let max = -Infinity;
  for (const p of points) {
    if (!Number.isFinite(p.value)) {
      continue;
    }
    last = p.value;
    sum += p.value;
    count++;
    if (p.value > max) {
      max = p.value;
    }
  }
  if (count === 0) {
    return undefined;
  }
  return { last, mean: sum / count, max };
}

function round(value: number): number {
  return Math.round(value * 10) / 10;
}
