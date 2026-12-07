import { DestroyRef, Injectable, inject } from '@angular/core';
import { AuthRedirect } from '../../core/auth/auth-redirect';
import { abortableSleep } from '../../core/metrics/live-feed';
import { AlertFeed } from './alert-feed';
import { AlertsApi } from './alerts-api';
import { ALERTS_SETTINGS } from './alerts-settings';

/**
 * The one {@link AlertFeed} of the application, shared by the alert page and
 * the header badge so a browser tab holds at most one WatchAlerts stream.
 * Consumers call {@link acquire} and release the returned handle (or let
 * `DestroyRef` do it); the stream runs while at least one consumer holds it.
 */
@Injectable({ providedIn: 'root' })
export class AlertsLive {
  private readonly api = inject(AlertsApi);
  private readonly redirect = inject(AuthRedirect);
  private users = 0;

  /** The shared feed; read its signals, do not start or stop it directly. */
  readonly feed = new AlertFeed(
    {
      listAlerts: (states, limit, signal) => this.api.listAlerts(states, limit, signal),
      watch: (options) => this.api.watchAlerts(options),
      sleep: abortableSleep,
      now: () => Date.now(),
      onUnauthenticated: () => this.redirect.sessionExpired(),
    },
    inject(ALERTS_SETTINGS),
  );

  /**
   * Registers a consumer and starts the feed for the first one. With a
   * `destroyRef` the consumer is released automatically. Returns the release
   * function (idempotent).
   */
  acquire(destroyRef?: DestroyRef): () => void {
    this.users++;
    if (this.users === 1 || !this.feed.running) {
      this.feed.start();
    }
    let released = false;
    const release = () => {
      if (released) {
        return;
      }
      released = true;
      this.users = Math.max(0, this.users - 1);
      if (this.users === 0) {
        this.feed.stop();
      }
    };
    destroyRef?.onDestroy(release);
    return release;
  }
}
