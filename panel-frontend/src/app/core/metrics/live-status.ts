import type { ZBadgeStatus } from 'zenit-ui';
import { TEXTE } from '../../i18n/texte';
import { errorMessage } from '../api/errors';
import type { FeedMode } from './live-feed';

/** Badge and explanation of the live connection state. */
export interface LiveStatusView {
  readonly badge: ZBadgeStatus;
  readonly text: string;
  /** Longer explanation for the tooltip; empty when the badge says it all. */
  readonly hint: string;
}

/** Maps the state of a {@link LiveFeed} to its badge. */
export function liveStatusView(mode: FeedMode, error: unknown, pollIntervalMs: number): LiveStatusView {
  switch (mode) {
    case 'live':
      return { badge: 'success', text: TEXTE.live.live, hint: '' };
    case 'reconnecting':
      return { badge: 'warning', text: TEXTE.live.unterbrochen, hint: '' };
    case 'polling':
      return error
        ? { badge: 'danger', text: TEXTE.live.fehler, hint: errorMessage(error) }
        : {
            badge: 'info',
            text: TEXTE.live.abfrage(Math.round(pollIntervalMs / 1000)),
            hint: TEXTE.live.abfrageHinweis,
          };
    case 'stopped':
      return { badge: 'neutral', text: TEXTE.live.gestoppt, hint: '' };
    default:
      return { badge: 'neutral', text: TEXTE.live.verbinde, hint: '' };
  }
}
