import type { LogViewerEntry } from '../../placeholders/log-viewer/log-viewer';

/** A container of a pod. */
export interface PodContainer {
  readonly name: string;
  readonly kind: 'init' | 'main' | 'ephemeral';
}

type Json = Record<string, unknown>;

function parse(json: string): Json {
  try {
    const v: unknown = JSON.parse(json);
    return v && typeof v === 'object' && !Array.isArray(v) ? (v as Json) : {};
  } catch {
    return {};
  }
}

function obj(v: unknown): Json {
  return v && typeof v === 'object' && !Array.isArray(v) ? (v as Json) : {};
}

function names(list: unknown): string[] {
  return Array.isArray(list)
    ? list.map((c) => obj(c)['name']).filter((n): n is string => typeof n === 'string' && n !== '')
    : [];
}

/** Containers of a pod object (main containers first, then init, then ephemeral). */
export function podContainers(json: string): PodContainer[] {
  const spec = obj(parse(json)['spec']);
  return [
    ...names(spec['containers']).map((name) => ({ name, kind: 'main' as const })),
    ...names(spec['initContainers']).map((name) => ({ name, kind: 'init' as const })),
    ...names(spec['ephemeralContainers']).map((name) => ({ name, kind: 'ephemeral' as const })),
  ];
}

/** `spec.replicas` of a workload; undefined when absent. */
export function specReplicas(json: string): number | undefined {
  const r = obj(parse(json)['spec'])['replicas'];
  return typeof r === 'number' && Number.isInteger(r) ? r : undefined;
}

/** `metadata.uid` and `kind` of an object. */
export function objectIdentity(json: string): { uid: string; kind: string } {
  const o = parse(json);
  const uid = obj(o['metadata'])['uid'];
  return {
    uid: typeof uid === 'string' ? uid : '',
    kind: typeof o['kind'] === 'string' ? o['kind'] : '',
  };
}

/** Labels of an object as "key=value" strings, sorted. */
export function objectLabels(json: string): string[] {
  const labels = obj(obj(parse(json)['metadata'])['labels']);
  return Object.entries(labels)
    .filter((e): e is [string, string] => typeof e[1] === 'string')
    .map(([k, v]) => (v ? `${k}=${v}` : k))
    .sort();
}

/** Owners of an object as "Kind/name". */
export function objectOwners(json: string): string[] {
  const refs = obj(parse(json)['metadata'])['ownerReferences'];
  return Array.isArray(refs)
    ? refs
        .map((r) => obj(r))
        .filter((r) => typeof r['kind'] === 'string' && typeof r['name'] === 'string')
        .map((r) => `${r['kind'] as string}/${r['name'] as string}`)
    : [];
}

/** `status.phase` (pods, namespaces, PVCs); empty when absent. */
export function objectPhase(json: string): string {
  const phase = obj(parse(json)['status'])['phase'];
  return typeof phase === 'string' ? phase : '';
}

/**
 * Unified line diff of two texts (LCS), with three lines of context and
 * `---`/`+++` headers. Empty when both are equal. Inputs longer than
 * `maxLines` are compared line by line without alignment, so the cost stays
 * bounded; `truncated` reports that.
 */
export function lineDiff(
  before: string,
  after: string,
  maxLines: number,
  labels: { before: string; after: string } = { before: 'vorher', after: 'nachher' },
): { text: string; truncated: boolean } {
  if (before === after) {
    return { text: '', truncated: false };
  }
  const a = before.replace(/\n$/, '').split('\n');
  const b = after.replace(/\n$/, '').split('\n');
  const truncated = a.length > maxLines || b.length > maxLines;
  const ops = truncated ? naiveOps(a.slice(0, maxLines), b.slice(0, maxLines)) : lcsOps(a, b);
  return { text: hunks(ops, labels), truncated };
}

interface Op {
  kind: ' ' | '-' | '+';
  text: string;
}

function lcsOps(a: readonly string[], b: readonly string[]): Op[] {
  const n = a.length;
  const m = b.length;
  const table = Array.from({ length: n + 1 }, () => new Uint32Array(m + 1));
  for (let i = n - 1; i >= 0; i--) {
    for (let j = m - 1; j >= 0; j--) {
      table[i][j] =
        a[i] === b[j] ? table[i + 1][j + 1] + 1 : Math.max(table[i + 1][j], table[i][j + 1]);
    }
  }
  const ops: Op[] = [];
  let i = 0;
  let j = 0;
  while (i < n && j < m) {
    if (a[i] === b[j]) {
      ops.push({ kind: ' ', text: a[i] });
      i++;
      j++;
    } else if (table[i + 1][j] >= table[i][j + 1]) {
      ops.push({ kind: '-', text: a[i++] });
    } else {
      ops.push({ kind: '+', text: b[j++] });
    }
  }
  while (i < n) {
    ops.push({ kind: '-', text: a[i++] });
  }
  while (j < m) {
    ops.push({ kind: '+', text: b[j++] });
  }
  return ops;
}

function naiveOps(a: readonly string[], b: readonly string[]): Op[] {
  const ops: Op[] = [];
  for (let i = 0; i < Math.max(a.length, b.length); i++) {
    if (a[i] === b[i]) {
      ops.push({ kind: ' ', text: a[i] });
      continue;
    }
    if (i < a.length) {
      ops.push({ kind: '-', text: a[i] });
    }
    if (i < b.length) {
      ops.push({ kind: '+', text: b[i] });
    }
  }
  return ops;
}

const CONTEXT = 3;

function hunks(ops: readonly Op[], labels: { before: string; after: string }): string {
  const out = [`--- ${labels.before}`, `+++ ${labels.after}`];
  const changed = ops.map((op, i) => (op.kind !== ' ' ? i : -1)).filter((i) => i >= 0);
  let k = 0;
  while (k < changed.length) {
    const start = Math.max(0, changed[k] - CONTEXT);
    let end = changed[k];
    while (k + 1 < changed.length && changed[k + 1] - end <= CONTEXT * 2) {
      end = changed[++k];
    }
    end = Math.min(ops.length - 1, end + CONTEXT);
    let oldLine = 1;
    let newLine = 1;
    for (let i = 0; i < start; i++) {
      if (ops[i].kind !== '+') oldLine++;
      if (ops[i].kind !== '-') newLine++;
    }
    const slice = ops.slice(start, end + 1);
    const oldCount = slice.filter((o) => o.kind !== '+').length;
    const newCount = slice.filter((o) => o.kind !== '-').length;
    out.push(`@@ -${oldLine},${oldCount} +${newLine},${newCount} @@`);
    slice.forEach((o) => out.push(`${o.kind}${o.text}`));
    k++;
  }
  return out.join('\n');
}

/** RFC 3339 timestamp at the start of a line (GetPodLogs with timestamps). */
const TIMESTAMP = /^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:\d\d)) (.*)$/s;
const ERROR_WORDS = /\b(error|err|fatal|panic|critical|crit|exception)\b|level=(error|fatal)/i;
const WARN_WORDS = /\b(warn|warning)\b|level=warn/i;

/** Pseudo priority of a log line: 3 error, 4 warning, 6 other (see `TEXTE.k8sExplorer.logs.stufen`). */
export function logPriority(message: string): number {
  if (ERROR_WORDS.test(message)) {
    return 3;
  }
  return WARN_WORDS.test(message) ? 4 : 6;
}

/**
 * Splits streamed log text into entries. `rest` is an incomplete last line
 * of the previous chunk; the result carries the new incomplete rest.
 */
export function splitLog(
  rest: string,
  chunk: string,
  container: string,
  nextId: number,
): { entries: LogViewerEntry[]; rest: string } {
  const text = rest + chunk;
  const parts = text.split('\n');
  const tail = parts.pop() ?? '';
  const entries = parts.map((line, i) => logEntry(line.replace(/\r$/, ''), container, nextId + i));
  return { entries, rest: tail };
}

/** One log line as viewer entry (timestamp split off when present). */
export function logEntry(line: string, container: string, id: number): LogViewerEntry {
  const m = TIMESTAMP.exec(line);
  const time = m ? new Date(m[1]) : undefined;
  const message = m ? m[2] : line;
  return {
    id: `l${id}`,
    time: time && !Number.isNaN(time.getTime()) ? time : undefined,
    priority: logPriority(message),
    unit: container,
    message,
  };
}

/** Appends entries and keeps at most `max` (the newest). */
export function capEntries(
  list: readonly LogViewerEntry[],
  add: readonly LogViewerEntry[],
  max: number,
): LogViewerEntry[] {
  const all = [...list, ...add];
  return all.length > max ? all.slice(all.length - max) : all;
}

/**
 * Splits an exec command at spaces into an argument array (no shell, no
 * quoting). Returns undefined when an argument does not match the pattern
 * or there are too many.
 */
export function parseCommand(
  text: string,
  pattern: RegExp,
  maxArguments: number,
): string[] | undefined {
  const args = text
    .trim()
    .split(/\s+/)
    .filter((a) => a !== '');
  if (args.length === 0 || args.length > maxArguments || !args.every((a) => pattern.test(a))) {
    return undefined;
  }
  return args;
}

/** Byte length of a string in UTF-8. */
export function utf8Length(text: string): number {
  return new TextEncoder().encode(text).length;
}
