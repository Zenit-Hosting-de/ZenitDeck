import type { DestroyRef } from '@angular/core';

/** Options for {@link onVisibleInterval}. */
export interface VisibleIntervalOptions {
  /** Whether becoming visible triggers an immediate callback run (defaults to `true`). */
  readonly refreshOnVisible?: boolean;
  /** Optional Angular `DestroyRef` used to automatically stop the interval. */
  readonly destroyRef?: DestroyRef;
}

/**
 * Runs `callback` every `intervalMs` while the document is visible.
 * Pauses the timer when the tab becomes hidden and optionally invokes
 * `callback` immediately when it becomes visible again. Returns an
 * idempotent `stop` function.
 */
export function onVisibleInterval(
  intervalMs: number,
  callback: () => void,
  options?: VisibleIntervalOptions,
): () => void {
  if (!Number.isFinite(intervalMs) || intervalMs <= 0) {
    return noop;
  }

  let timer: ReturnType<typeof setInterval> | undefined;
  let stopped = false;

  const clearTimer = () => {
    if (timer !== undefined) {
      clearInterval(timer);
      timer = undefined;
    }
  };

  const startTimer = () => {
    if (!stopped && timer === undefined) {
      timer = setInterval(callback, intervalMs);
    }
  };

  const doc = typeof document === 'undefined' ? undefined : document;

  const onVisibilityChange = () => {
    if (stopped || !doc) {
      return;
    }
    if (doc.visibilityState === 'hidden') {
      clearTimer();
      return;
    }
    if (timer === undefined) {
      try {
        if (options?.refreshOnVisible !== false) {
          callback();
        }
      } finally {
        startTimer();
      }
    }
  };

  if (!doc) {
    startTimer();
  } else {
    if (doc.visibilityState !== 'hidden') {
      startTimer();
    }
    doc.addEventListener('visibilitychange', onVisibilityChange);
  }

  const stop = () => {
    if (stopped) {
      return;
    }
    stopped = true;
    clearTimer();
    doc?.removeEventListener('visibilitychange', onVisibilityChange);
  };

  options?.destroyRef?.onDestroy(stop);
  return stop;
}

function noop(): void {
  // No interval was started.
}
