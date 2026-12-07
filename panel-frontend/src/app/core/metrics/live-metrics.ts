import { DestroyRef, inject } from '@angular/core';
import { MetricsApi } from '../api/metrics-api';
import { AuthRedirect } from '../auth/auth-redirect';
import { APP_SETTINGS } from '../settings/app-settings';
import { LiveFeed, abortableSleep } from './live-feed';

/**
 * Creates a {@link LiveFeed} wired to the panel API. Must run in an injection
 * context (a component field or constructor); the feed stops when that
 * context is destroyed. Call `start(ids)` to begin.
 */
export function injectLiveFeed(): LiveFeed {
  const api = inject(MetricsApi);
  const redirect = inject(AuthRedirect);
  const settings = inject(APP_SETTINGS).metrics;
  const feed = new LiveFeed(
    {
      watch: (ids, options) => api.watchLatest(ids, options),
      getLatest: (ids, signal) => api.getLatest(ids, signal),
      sleep: abortableSleep,
      now: () => Date.now(),
      onUnauthenticated: () => redirect.sessionExpired(),
    },
    settings,
  );
  inject(DestroyRef).onDestroy(() => feed.stop());
  return feed;
}
