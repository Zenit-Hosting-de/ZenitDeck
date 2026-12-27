import { Code, ConnectError } from '@connectrpc/connect';
import { describe, expect, it } from 'vitest';
import { containersError, type ContainersErrorKind } from './containers-errors';
import { TEXTE } from '../../i18n/texte';

describe('containersError', () => {
  const cases: { code: Code; kind: ContainersErrorKind; message?: string }[] = [
    { code: Code.Unavailable, kind: 'offline', message: TEXTE.container.fehler.offline },
    { code: Code.FailedPrecondition, kind: 'rejected', message: TEXTE.container.fehler.abgelehnt },
    {
      code: Code.PermissionDenied,
      kind: 'forbidden',
      message: TEXTE.container.fehler.keineBerechtigung,
    },
    { code: Code.InvalidArgument, kind: 'invalid', message: TEXTE.container.fehler.ungueltig },
    { code: Code.NotFound, kind: 'notFound' },
    { code: Code.Aborted, kind: 'conflict' },
    { code: Code.AlreadyExists, kind: 'conflict' },
    { code: Code.Unimplemented, kind: 'unsupported' },
    { code: Code.Internal, kind: 'other' },
  ];
  for (const c of cases) {
    it(`maps ${Code[c.code]} to ${c.kind}`, () => {
      const view = containersError(new ConnectError('raw detail', c.code));
      expect(view.kind).toBe(c.kind);
      if (c.message) {
        expect(view.message).toBe(c.message);
      }
      expect(view.message).not.toBe('');
    });
  }

  it('maps fresh MFA PermissionDenied to freshMfa instead of forbidden', () => {
    const view = containersError(
      new ConnectError('fresh second factor required: remove container', Code.PermissionDenied),
    );
    expect(view.kind).toBe('freshMfa');
    expect(view.message).not.toBe(TEXTE.container.fehler.keineBerechtigung);
    expect(view.message).toContain('zweiten Faktor');
  });
});
