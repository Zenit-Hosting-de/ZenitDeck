import { DestroyRef, inject } from '@angular/core';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { abortableSleep } from '../../core/metrics/live-feed';
import { JournalSession } from './journal-session';
import { ServicesApi } from './services-api';
import { SERVICES_SETTINGS } from './services-settings';

/**
 * Creates a {@link JournalSession} wired to the panel API. Must run in an
 * injection context; the session stops when that context is destroyed.
 */
export function injectJournalSession(): JournalSession {
  const api = inject(ServicesApi);
  const redirect = inject(AuthRedirect);
  const settings = inject(SERVICES_SETTINGS).journal;
  const session = new JournalSession(
    {
      query: (params, signal) => api.queryJournal(params, signal),
      follow: (filter, backlog, options) => api.followJournal(filter, backlog, options),
      sleep: abortableSleep,
      now: () => Date.now(),
      onUnauthenticated: () => redirect.sessionExpired(),
    },
    settings,
  );
  inject(DestroyRef).onDestroy(() => session.stop());
  return session;
}
