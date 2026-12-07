import { DestroyRef, inject } from '@angular/core';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { abortableSleep } from '../../core/metrics/live-feed';
import { JobWatch } from './job-watch';
import { UpdatesApi } from './updates-api';
import { UPDATES_SETTINGS } from './updates-settings';

/**
 * Creates a {@link JobWatch} wired to the panel API. Must run in an injection
 * context; the watch stops when that context is destroyed.
 */
export function injectJobWatch(): JobWatch {
  const api = inject(UpdatesApi);
  const redirect = inject(AuthRedirect);
  const watch = new JobWatch(
    {
      getJob: (jobId, signal) => api.getJob(jobId, signal),
      watch: (jobId, afterSeq, options) => api.watchJob(jobId, afterSeq, options),
      sleep: abortableSleep,
      onUnauthenticated: () => redirect.sessionExpired(),
    },
    inject(UPDATES_SETTINGS).jobs,
  );
  inject(DestroyRef).onDestroy(() => watch.stop());
  return watch;
}
