import { Code, ConnectError } from '@connectrpc/connect';
import { TEXTE } from '../../i18n/texte';
import { backupsError } from './backups-errors';

const F = TEXTE.backups.fehler;

describe('backupsError', () => {
  it('maps network errors with empty detail', () => {
    expect(backupsError(new TypeError('Failed to fetch'))).toEqual({
      message: TEXTE.fehler.netzwerk,
      detail: '',
    });
    const wrapped = new ConnectError('fetch failed', Code.Unknown, undefined, undefined, new TypeError('net'));
    expect(backupsError(wrapped)).toEqual({
      message: TEXTE.fehler.netzwerk,
      detail: '',
    });
  });

  it.each([
    [Code.Unavailable, F.offline],
    [Code.FailedPrecondition, F.abgelehnt],
    [Code.PermissionDenied, F.keineBerechtigung],
    [Code.InvalidArgument, F.ungueltig],
    [Code.NotFound, F.nichtGefunden],
    [Code.Aborted, F.konflikt],
    [Code.AlreadyExists, F.konflikt],
    [Code.DeadlineExceeded, F.zeitueberschreitung],
  ])('maps %s to the expected German message preserving detail', (code, message) => {
    expect(backupsError(new ConnectError('raw info', code))).toEqual({
      message,
      detail: 'raw info',
    });
  });

  it('falls back to sonstiges for other errors', () => {
    expect(backupsError(new ConnectError('boom', Code.Internal))).toEqual({
      message: F.sonstiges,
      detail: 'boom',
    });
    expect(backupsError(new ConnectError('', Code.Internal))).toEqual({
      message: F.sonstiges,
      detail: TEXTE.fehler.allgemein,
    });
  });
});
