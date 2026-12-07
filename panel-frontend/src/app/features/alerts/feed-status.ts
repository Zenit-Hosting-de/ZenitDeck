import type { ZBadgeStatus } from 'zenit-ui';
import { errorMessage } from '../../core/api/errors';
import type { AlertFeedMode } from './alert-feed';
import { TEXTE } from '../../i18n/texte';

/** Badge and explanation of the live state of the alert feed. */
export interface FeedStatusView {
  readonly badge: ZBadgeStatus;
  readonly text: string;
  /** Longer explanation for the tooltip; empty when the badge says it all. */
  readonly hint: string;
}

/** Maps the state of an {@link AlertFeed} to its badge. */
export function feedStatusView(
  mode: AlertFeedMode,
  error: unknown,
  pollIntervalMs: number,
): FeedStatusView {
  const L = TEXTE.alarme.live;
  switch (mode) {
    case 'live':
      return error
        ? { badge: 'warning', text: L.live, hint: errorMessage(error) }
        : { badge: 'success', text: L.live, hint: '' };
    case 'reconnecting':
      return { badge: 'warning', text: L.unterbrochen, hint: L.unterbrochenHinweis };
    case 'polling':
      return error
        ? { badge: 'danger', text: L.fehler, hint: errorMessage(error) }
        : {
            badge: 'info',
            text: L.abfrage(Math.round(pollIntervalMs / 1000)),
            hint: L.abfrageHinweis,
          };
    case 'stopped':
      return { badge: 'neutral', text: L.gestoppt, hint: '' };
    default:
      return { badge: 'neutral', text: L.verbinde, hint: '' };
  }
}
