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

  it('maps Unauthenticated to unauthenticated with raw detail', () => {
    const view = containersError(new ConnectError('session expired', Code.Unauthenticated));
    expect(view.kind).toBe('unauthenticated');
    expect(view.detail).toBe('session expired');
    expect(view.message).toBe(TEXTE.app.sitzungAbgelaufen);
  });

  it('maps TypeError and ConnectError wrapping TypeError to other with network message and empty detail', () => {
    const direct = containersError(new TypeError('Failed to fetch'));
    expect(direct.kind).toBe('other');
    expect(direct.message).toBe(TEXTE.fehler.netzwerk);
    expect(direct.detail).toBe('');

    const wrapped = containersError(
      new ConnectError('network down', Code.Unavailable, undefined, undefined, new TypeError('fetch')),
    );
    expect(wrapped.kind).toBe('other');
    expect(wrapped.message).toBe(TEXTE.fehler.netzwerk);
    expect(wrapped.detail).toBe('');
  });
});
