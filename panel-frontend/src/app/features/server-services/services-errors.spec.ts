import { Code, ConnectError } from '@connectrpc/connect';
import { isPermanent, servicesError, type ServicesErrorKind } from './services-errors';
import { TEXTE } from '../../i18n/texte';

describe('servicesError', () => {
  it.each<{ code: Code; kind: ServicesErrorKind; message?: string }>([
    { code: Code.Unavailable, kind: 'offline', message: TEXTE.dienste.fehler.offline },
    { code: Code.FailedPrecondition, kind: 'rejected', message: TEXTE.dienste.fehler.abgelehnt },
    { code: Code.PermissionDenied, kind: 'forbidden', message: TEXTE.dienste.fehler.keineBerechtigung },
    { code: Code.InvalidArgument, kind: 'invalid', message: TEXTE.dienste.fehler.ungueltig },
    { code: Code.Unimplemented, kind: 'unsupported', message: TEXTE.dienste.fehler.nichtUnterstuetzt },
    { code: Code.Unauthenticated, kind: 'unauthenticated' },
    { code: Code.Internal, kind: 'other' },
  ])('maps $kind', ({ code, kind, message }) => {
    const view = servicesError(new ConnectError('agent says no', code));
    expect(view.kind).toBe(kind);
    expect(view.detail).toBe('agent says no');
    if (message) {
      expect(view.message).toBe(message);
    }
    expect(view.message.length).toBeGreaterThan(0);
  });

  it('treats a rejected fetch as a network error without detail', () => {
    const view = servicesError(new TypeError('Failed to fetch'));
    expect(view.kind).toBe('other');
    expect(view.detail).toBe('');
  });

  it.each<{ kind: ServicesErrorKind; want: boolean }>([
    { kind: 'offline', want: false },
    { kind: 'other', want: false },
    { kind: 'rejected', want: true },
    { kind: 'forbidden', want: true },
    { kind: 'invalid', want: true },
    { kind: 'unsupported', want: true },
  ])('isPermanent($kind) = $want', ({ kind, want }) => {
    expect(isPermanent(kind)).toBe(want);
  });
});
