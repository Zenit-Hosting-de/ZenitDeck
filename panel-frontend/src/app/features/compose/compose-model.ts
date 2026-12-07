import type { ZBadgeStatus } from 'zenit-ui';
import type { ComposeDeployment } from '../../../gen/zenitdeck/api/v1/containers_pb';
import { TEXTE } from '../../i18n/texte';

/** One row of the environment editor. */
export interface EnvRow {
  /** Stable key for `@for` tracking. */
  readonly uid: number;
  readonly key: string;
  /** New value; for stored rows empty means "keep the stored value". */
  readonly value: string;
  /** Masks the value input (UI only; the panel encrypts every value). */
  readonly secret: boolean;
  /** The key exists on the panel (its value is never returned). */
  readonly stored: boolean;
  /** Stored row marked for removal. */
  readonly removed: boolean;
}

let nextUid = 1;

/** A new, empty row; new rows are secret by default. */
export function newEnvRow(key = '', value = '', secret = true): EnvRow {
  return { uid: nextUid++, key, value, secret, stored: false, removed: false };
}

/** Rows for the stored keys of a stack (values unknown, masked). */
export function storedEnvRows(keys: readonly string[]): EnvRow[] {
  return [...keys]
    .sort()
    .map((key) => ({ uid: nextUid++, key, value: '', secret: true, stored: true, removed: false }));
}

/** Limits of {@link validateEnv}. */
export interface EnvLimits {
  readonly keyPattern: RegExp;
  readonly maxVars: number;
  readonly maxValueBytes: number;
}

/** Validation result: error text per row uid (key or value), plus a list-level error. */
export interface EnvValidation {
  readonly rowErrors: ReadonlyMap<number, string>;
  readonly listError: string;
  readonly valid: boolean;
}

/** Checks names (pattern, duplicates), value sizes and the number of variables. */
export function validateEnv(rows: readonly EnvRow[], limits: EnvLimits): EnvValidation {
  const E = TEXTE.compose.editor;
  const errors = new Map<number, string>();
  const active = rows.filter((r) => !r.removed && !(r.key === '' && r.value === '' && !r.stored));
  const counts = new Map<string, number>();
  for (const r of active) {
    counts.set(r.key, (counts.get(r.key) ?? 0) + 1);
  }
  const encoder = new TextEncoder();
  for (const r of active) {
    if (!limits.keyPattern.test(r.key)) {
      errors.set(r.uid, E.keyUngueltig);
    } else if ((counts.get(r.key) ?? 0) > 1) {
      errors.set(r.uid, E.keyDoppelt);
    } else if (encoder.encode(r.value).length > limits.maxValueBytes) {
      errors.set(r.uid, E.wertZuLang(limits.maxValueBytes));
    }
  }
  const listError = active.length > limits.maxVars ? E.zuVieleVariablen(limits.maxVars) : '';
  return { rowErrors: errors, listError, valid: errors.size === 0 && listError === '' };
}

/** What a save sends: values to set and stored keys to remove. */
export interface EnvChange {
  readonly env: Record<string, string>;
  readonly removeKeys: string[];
}

/**
 * Turns the editor rows into the request fields: new rows (non-empty key)
 * are set, stored rows only when a new value was typed, removed stored rows
 * go to `removeKeys`. A stored key that was renamed counts as a new key
 * (the old one is not removed unless marked).
 */
export function envChange(rows: readonly EnvRow[]): EnvChange {
  const env: Record<string, string> = {};
  const removeKeys: string[] = [];
  for (const r of rows) {
    if (r.removed) {
      if (r.stored) {
        removeKeys.push(r.key);
      }
      continue;
    }
    if (r.key === '') {
      continue;
    }
    if (!r.stored || r.value !== '') {
      env[r.key] = r.value;
    }
  }
  return { env, removeKeys: removeKeys.sort() };
}

/** Badge and text of a deployment state. */
export function deploymentStateView(state: string): { text: string; badge: ZBadgeStatus } {
  const key = state.toLowerCase();
  const badge: ZBadgeStatus =
    key === 'deployed'
      ? 'success'
      : key === 'failed'
        ? 'danger'
        : key === 'deploying' || key === 'stopping'
          ? 'info'
          : key === 'pending'
            ? 'warning'
            : 'neutral';
  return { text: TEXTE.compose.deployments.zustaende[key] ?? state, badge };
}

/** True for states in which a deploy job has finished. */
export function isTerminal(state: string): boolean {
  const key = state.toLowerCase();
  return key === 'deployed' || key === 'failed' || key === 'stopped';
}

/** Progress of a deploy: the tracked deployments (by server) and counts. */
export interface DeployProgress {
  readonly items: readonly ComposeDeployment[];
  readonly done: number;
  readonly ok: number;
  readonly total: number;
  readonly finished: boolean;
}

/**
 * Picks the deployments of `serverIds` from a ListDeployments answer. A
 * deployment counts as finished when it is in a terminal state and belongs
 * to one of the started jobs (older results of the same server do not count).
 */
export function deployProgress(
  all: readonly ComposeDeployment[],
  serverIds: readonly string[],
  jobIds: ReadonlySet<string>,
): DeployProgress {
  const items = serverIds
    .map((id) => all.find((d) => d.serverId === id))
    .filter((d): d is ComposeDeployment => d !== undefined);
  const current = (d: ComposeDeployment) => jobIds.size === 0 || jobIds.has(d.jobId);
  const done = items.filter((d) => current(d) && isTerminal(d.state)).length;
  const ok = items.filter((d) => current(d) && d.state.toLowerCase() === 'deployed').length;
  return {
    items,
    done,
    ok,
    total: serverIds.length,
    finished: serverIds.length > 0 && done === serverIds.length,
  };
}

/** Byte size of a string (UTF-8). */
export function byteLength(s: string): number {
  return new TextEncoder().encode(s).length;
}
