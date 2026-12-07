import { DestroyRef, inject } from '@angular/core';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { abortableSleep } from '../../core/metrics/live-feed';
import { RolloutWatch } from './rollout-watch';
import { RolloutsApi } from './rollouts-api';
import { ROLLOUTS_SETTINGS } from './rollouts-settings';

/**
 * Creates a {@link RolloutWatch} wired to the panel API. Must run in an
 * injection context; the watch stops when that context is destroyed.
 */
export function injectRolloutWatch(): RolloutWatch {
  const api = inject(RolloutsApi);
  const redirect = inject(AuthRedirect);
  const watch = new RolloutWatch(
    {
      getRollout: (id, signal) => api.getRollout(id, signal),
      watch: (id, options) => api.watchRollout(id, options),
      sleep: abortableSleep,
      onUnauthenticated: () => redirect.sessionExpired(),
    },
    inject(ROLLOUTS_SETTINGS).watch,
  );
  inject(DestroyRef).onDestroy(() => watch.stop());
  return watch;
}
