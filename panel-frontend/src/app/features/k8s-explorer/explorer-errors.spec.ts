import { Code, ConnectError } from '@connectrpc/connect';
import { explorerError, explorerErrorText } from './explorer-errors';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sExplorer;

describe('explorerError', () => {
  it.each([
    { code: Code.Unavailable, msg: 'agent offline', expected: T.fehler.offline },
    { code: Code.PermissionDenied, msg: 'forbidden', expected: T.fehler.keineBerechtigung },
    {
      code: Code.PermissionDenied,
      msg: 'fresh second factor required',
      expected: T.fehler.zweiterFaktor,
    },
    { code: Code.NotFound, msg: 'gone', expected: T.fehler.nichtGefunden },
    { code: Code.Aborted, msg: 'conflict', expected: T.fehler.konflikt },
    { code: Code.FailedPrecondition, msg: 'cluster is readonly', expected: T.fehler.nurLesen },
    { code: Code.FailedPrecondition, msg: 'confirm_name', expected: T.fehler.ungueltig },
    { code: Code.ResourceExhausted, msg: 'slow', expected: T.fehler.zuViel },
    { code: Code.Internal, msg: 'x', expected: T.fehler.sonstiges },
  ])('maps $code "$msg"', ({ code, msg, expected }) => {
    const view = explorerError(new ConnectError(msg, code));
    expect(view.message).toBe(expected);
    expect(view.detail).toBe(msg);
  });

  it('joins message and detail for toasts', () => {
    expect(explorerErrorText(new ConnectError('gone', Code.NotFound))).toBe(
      `${T.fehler.nichtGefunden} (gone)`,
    );
  });
});
