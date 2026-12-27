import { Code, ConnectError } from '@connectrpc/connect';
import { helmError, helmErrorText } from './helm-errors';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.helm;

describe('helmError', () => {
  const F = T.fehler;
  it.each([
    { code: Code.Unavailable, msg: 'agent offline', expected: F.offline },
    { code: Code.PermissionDenied, msg: 'forbidden', expected: F.keineBerechtigung },
    { code: Code.PermissionDenied, msg: 'fresh second factor required', expected: F.zweiterFaktor },
    { code: Code.InvalidArgument, msg: 'bad name', expected: F.ungueltig },
    { code: Code.NotFound, msg: 'gone', expected: F.nichtGefunden },
    { code: Code.AlreadyExists, msg: 'release exists', expected: F.existiert },
    { code: Code.Aborted, msg: 'plan digest mismatch', expected: F.planVeraltet },
    { code: Code.Aborted, msg: 'another operation in progress', expected: F.konflikt },
    { code: Code.FailedPrecondition, msg: 'cluster is readonly', expected: F.nurLesen },
    { code: Code.FailedPrecondition, msg: 'plan expired', expected: F.planVeraltet },
    { code: Code.FailedPrecondition, msg: 'helm disabled', expected: F.vorbedingung },
    { code: Code.ResourceExhausted, msg: 'too large', expected: F.zuViel },
    { code: Code.DeadlineExceeded, msg: 'slow', expected: F.zeitueberschreitung },
    { code: Code.Internal, msg: 'x', expected: F.sonstiges },
  ])('maps $code "$msg"', ({ code, msg, expected }) => {
    const view = helmError(new ConnectError(msg, code));
    expect(view.message).toBe(expected);
    expect(view.detail).toBe(msg);
  });

  it('maps Unauthenticated and network errors', () => {
    expect(helmError(new ConnectError('expired', Code.Unauthenticated)).detail).toBe('expired');
    const netErr = helmError(new TypeError('Failed to fetch'));
    expect(netErr.message).toBeTruthy();
  });

  it('joins message and detail for toasts and omits empty detail', () => {
    expect(helmErrorText(new ConnectError('gone', Code.NotFound))).toBe(
      `${F.nichtGefunden} (gone)`,
    );
    expect(helmErrorText(new ConnectError('', Code.NotFound))).toBe(F.nichtGefunden);
  });
});
