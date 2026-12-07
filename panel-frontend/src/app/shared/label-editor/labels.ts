import type { Labels } from '../../core/api/server-api';

/** One editable label: a key and a value. */
export interface LabelRow {
  key: string;
  value: string;
}

/**
 * Allowed label keys: lower-case letters, digits, "-", "_", "." and "/",
 * starting and ending with a letter or digit (Kubernetes-like).
 */
export const LABEL_KEY_PATTERN = /^[a-z0-9]([a-z0-9._/-]*[a-z0-9])?$/;

/** Converts a label map into rows, sorted by key for a stable order. */
export function labelsToRows(labels: Labels): LabelRow[] {
  return Object.keys(labels)
    .sort((a, b) => a.localeCompare(b))
    .map((key) => ({ key, value: labels[key] ?? '' }));
}

/** Converts rows into a label map. Keys are trimmed; empty rows are dropped. */
export function rowsToLabels(rows: readonly LabelRow[]): Labels {
  const labels: Labels = {};
  for (const row of rows) {
    const key = row.key.trim();
    if (key !== '') {
      labels[key] = row.value.trim();
    }
  }
  return labels;
}

/** Returns the first key that occurs more than once, ignoring empty keys. */
export function duplicateKey(rows: readonly LabelRow[]): string | undefined {
  const seen = new Set<string>();
  for (const row of rows) {
    const key = row.key.trim();
    if (key === '') {
      continue;
    }
    if (seen.has(key)) {
      return key;
    }
    seen.add(key);
  }
  return undefined;
}

/** True if both maps hold the same entries. */
export function sameLabels(a: Labels, b: Labels): boolean {
  const keysA = Object.keys(a);
  return keysA.length === Object.keys(b).length && keysA.every((key) => b[key] === a[key]);
}

/** Result of {@link parseLabelFilter}. */
export type LabelFilterResult =
  | { readonly ok: true; readonly labels: Labels }
  | { readonly ok: false; readonly invalidEntry: string };

/**
 * Parses a filter such as `env=prod, rolle=web` into a label selector.
 * Entries are separated by commas; each one needs a valid key, "=" and a value
 * (which may be empty). An empty text yields an empty selector.
 */
export function parseLabelFilter(text: string): LabelFilterResult {
  const labels: Labels = {};
  for (const raw of text.split(',')) {
    const entry = raw.trim();
    if (entry === '') {
      continue;
    }
    const eq = entry.indexOf('=');
    const key = eq < 0 ? '' : entry.slice(0, eq).trim();
    if (eq < 0 || !LABEL_KEY_PATTERN.test(key)) {
      return { ok: false, invalidEntry: entry };
    }
    labels[key] = entry.slice(eq + 1).trim();
  }
  return { ok: true, labels };
}

/** Formats a label as `key=value`. */
export function formatLabel(key: string, value: string): string {
  return `${key}=${value}`;
}
