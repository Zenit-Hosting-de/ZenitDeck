import type { DestroyRef } from '@angular/core';
import { onVisibleInterval } from './visibility';

describe('onVisibleInterval', () => {
  let visibilityState: DocumentVisibilityState;
  let visibilityDescriptor: PropertyDescriptor | undefined;

  function setVisibility(state: DocumentVisibilityState): void {
    visibilityState = state;
    document.dispatchEvent(new Event('visibilitychange'));
  }

  beforeEach(() => {
    vi.useFakeTimers();
    visibilityState = 'visible';
    visibilityDescriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState');
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => visibilityState,
    });
  });

  afterEach(() => {
    vi.useRealTimers();
    if (visibilityDescriptor) {
      Object.defineProperty(document, 'visibilityState', visibilityDescriptor);
    } else {
      delete (document as { visibilityState?: DocumentVisibilityState }).visibilityState;
    }
    vi.restoreAllMocks();
  });

  it('runs on the normal cadence while visible', () => {
    const callback = vi.fn();
    const stop = onVisibleInterval(1000, callback);

    vi.advanceTimersByTime(3500);
    expect(callback).toHaveBeenCalledTimes(3);

    stop();
    vi.advanceTimersByTime(2000);
    expect(callback).toHaveBeenCalledTimes(3);
  });

  it('pauses when hidden and resumes with an immediate refresh when visible', () => {
    const callback = vi.fn();
    const stop = onVisibleInterval(1000, callback);

    vi.advanceTimersByTime(1000);
    expect(callback).toHaveBeenCalledTimes(1);

    setVisibility('hidden');
    vi.advanceTimersByTime(5000);
    expect(callback).toHaveBeenCalledTimes(1);

    setVisibility('visible');
    expect(callback).toHaveBeenCalledTimes(2);

    vi.advanceTimersByTime(2000);
    expect(callback).toHaveBeenCalledTimes(4);

    stop();
  });

  it('skips the immediate refresh when refreshOnVisible is false', () => {
    const callback = vi.fn();
    const stop = onVisibleInterval(1000, callback, { refreshOnVisible: false });

    setVisibility('hidden');
    vi.advanceTimersByTime(3000);
    expect(callback).toHaveBeenCalledTimes(0);

    setVisibility('visible');
    expect(callback).toHaveBeenCalledTimes(0);

    vi.advanceTimersByTime(1000);
    expect(callback).toHaveBeenCalledTimes(1);

    stop();
  });

  it('does not start the timer if created while hidden until becoming visible', () => {
    visibilityState = 'hidden';
    const callback = vi.fn();
    const stop = onVisibleInterval(1000, callback);

    vi.advanceTimersByTime(3000);
    expect(callback).toHaveBeenCalledTimes(0);

    setVisibility('visible');
    expect(callback).toHaveBeenCalledTimes(1);

    vi.advanceTimersByTime(2000);
    expect(callback).toHaveBeenCalledTimes(3);

    stop();
  });

  it('ignores duplicate visible events while the timer is already running', () => {
    const callback = vi.fn();
    const stop = onVisibleInterval(1000, callback);

    setVisibility('visible');
    expect(callback).toHaveBeenCalledTimes(0);

    vi.advanceTimersByTime(1000);
    expect(callback).toHaveBeenCalledTimes(1);

    stop();
  });

  it.each([0, -500, Number.NaN, Number.POSITIVE_INFINITY, Number.NEGATIVE_INFINITY])(
    'returns a no-op stop function for invalid interval %s',
    (intervalMs) => {
      const addSpy = vi.spyOn(document, 'addEventListener');
      const onDestroy = vi.fn();
      const destroyRef = { onDestroy } as unknown as DestroyRef;
      const callback = vi.fn();

      const stop = onVisibleInterval(intervalMs, callback, { destroyRef });
      vi.advanceTimersByTime(5000);

      expect(callback).not.toHaveBeenCalled();
      expect(addSpy).not.toHaveBeenCalled();
      expect(onDestroy).not.toHaveBeenCalled();
      expect(() => stop()).not.toThrow();
    },
  );

  it('registers cleanup with destroyRef when provided', () => {
    let cleanup: (() => void) | undefined;
    const destroyRef = {
      onDestroy: vi.fn((cb: () => void) => {
        cleanup = cb;
        return vi.fn();
      }),
    } as unknown as DestroyRef;
    const removeSpy = vi.spyOn(document, 'removeEventListener');
    const callback = vi.fn();

    onVisibleInterval(1000, callback, { destroyRef });
    vi.advanceTimersByTime(1000);
    expect(callback).toHaveBeenCalledTimes(1);

    cleanup?.();
    expect(removeSpy).toHaveBeenCalledWith('visibilitychange', expect.any(Function));

    setVisibility('hidden');
    setVisibility('visible');
    vi.advanceTimersByTime(3000);
    expect(callback).toHaveBeenCalledTimes(1);
  });

  it('makes stop idempotent and removes the visibilitychange listener once', () => {
    const removeSpy = vi.spyOn(document, 'removeEventListener');
    const callback = vi.fn();
    const stop = onVisibleInterval(1000, callback);

    stop();
    stop();
    expect(removeSpy).toHaveBeenCalledTimes(1);

    setVisibility('hidden');
    setVisibility('visible');
    vi.advanceTimersByTime(3000);
    expect(callback).not.toHaveBeenCalled();
  });

  it('does not restart the interval if callback calls stop on visible refresh', () => {
    const handle: { stop?: () => void } = {};
    const callback = vi.fn(() => {
      handle.stop?.();
    });
    handle.stop = onVisibleInterval(1000, callback);

    setVisibility('hidden');
    setVisibility('visible');
    expect(callback).toHaveBeenCalledTimes(1);

    vi.advanceTimersByTime(3000);
    expect(callback).toHaveBeenCalledTimes(1);
  });

  it('works safely when document is undefined (SSR)', () => {
    const originalDocument = globalThis.document;
    vi.stubGlobal('document', undefined);
    try {
      const callback = vi.fn();
      const stop = onVisibleInterval(500, callback);
      vi.advanceTimersByTime(1500);
      expect(callback).toHaveBeenCalledTimes(3);
      stop();
      stop();
      vi.advanceTimersByTime(1000);
      expect(callback).toHaveBeenCalledTimes(3);
    } finally {
      vi.stubGlobal('document', originalDocument);
    }
  });
});
