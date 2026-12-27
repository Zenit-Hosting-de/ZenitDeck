import { Code, ConnectError } from '@connectrpc/connect';
import { errorMessage } from '../../core/api/errors';
import { TEXTE } from '../../i18n/texte';
import { feedStatusView } from './feed-status';

const L = TEXTE.alarme.live;

describe('feedStatusView', () => {
  const err = new ConnectError('down', Code.Unavailable);

  it('maps live without and with error', () => {
    expect(feedStatusView('live', undefined, 15_000)).toEqual({
      badge: 'success',
      text: L.live,
      hint: '',
    });
    expect(feedStatusView('live', err, 15_000)).toEqual({
      badge: 'warning',
      text: L.live,
      hint: errorMessage(err),
    });
  });

  it('maps reconnecting', () => {
    expect(feedStatusView('reconnecting', undefined, 15_000)).toEqual({
      badge: 'warning',
      text: L.unterbrochen,
      hint: L.unterbrochenHinweis,
    });
  });

  it('maps polling with rounded seconds and error', () => {
    expect(feedStatusView('polling', undefined, 15_400)).toEqual({
      badge: 'info',
      text: L.abfrage(15),
      hint: L.abfrageHinweis,
    });
    expect(feedStatusView('polling', undefined, 15_600)).toEqual({
      badge: 'info',
      text: L.abfrage(16),
      hint: L.abfrageHinweis,
    });
    expect(feedStatusView('polling', err, 15_000)).toEqual({
      badge: 'danger',
      text: L.fehler,
      hint: errorMessage(err),
    });
  });

  it('maps stopped and connecting', () => {
    expect(feedStatusView('stopped', undefined, 15_000)).toEqual({
      badge: 'neutral',
      text: L.gestoppt,
      hint: '',
    });
    expect(feedStatusView('connecting', undefined, 15_000)).toEqual({
      badge: 'neutral',
      text: L.verbinde,
      hint: '',
    });
  });
});
