import { Code, ConnectError } from '@connectrpc/connect';
import { TEXTE } from '../../i18n/texte';
import type { FeedMode } from './live-feed';
import { liveStatusView } from './live-status';

describe('liveStatusView', () => {
  it.each<{ mode: FeedMode; error?: unknown; badge: string; text: string }>([
    { mode: 'connecting', badge: 'neutral', text: TEXTE.live.verbinde },
    { mode: 'live', badge: 'success', text: TEXTE.live.live },
    { mode: 'reconnecting', badge: 'warning', text: TEXTE.live.unterbrochen },
    { mode: 'polling', badge: 'info', text: TEXTE.live.abfrage(15) },
    { mode: 'polling', error: new ConnectError('x', Code.Unavailable), badge: 'danger', text: TEXTE.live.fehler },
    { mode: 'stopped', badge: 'neutral', text: TEXTE.live.gestoppt },
  ])('$mode ($badge)', ({ mode, error, badge, text }) => {
    const view = liveStatusView(mode, error, 15_000);
    expect(view.badge).toBe(badge);
    expect(view.text).toBe(text);
  });

  it('explains the polling fallback and errors', () => {
    expect(liveStatusView('polling', undefined, 15_000).hint).toBe(TEXTE.live.abfrageHinweis);
    expect(liveStatusView('polling', new ConnectError('x', Code.Unavailable), 15_000).hint).toBe(
      TEXTE.fehler.nichtVerfuegbar,
    );
  });
});
