import { Code, ConnectError } from '@connectrpc/connect';
import { errorMessage } from '../../core/api/errors';
import { TEXTE } from '../../i18n/texte';
import { alertsError, alertsErrorText } from './alerts-errors';

describe('alertsError', () => {
  it('maps network errors without exposing a detail line', () => {
    const typeErr = new TypeError('Failed to fetch');
    expect(alertsError(typeErr)).toEqual({
      message: errorMessage(typeErr),
      detail: '',
    });

    const wrapped = new ConnectError('fetch failed', Code.Unavailable, undefined, undefined, typeErr);
    expect(alertsError(wrapped)).toEqual({
      message: errorMessage(wrapped),
      detail: '',
    });
  });

  it.each([
    ['PermissionDenied', Code.PermissionDenied, TEXTE.alarme.fehler.keineBerechtigung],
    ['InvalidArgument', Code.InvalidArgument, TEXTE.alarme.fehler.ungueltig],
    ['FailedPrecondition', Code.FailedPrecondition, TEXTE.alarme.fehler.ungueltig],
    ['NotFound', Code.NotFound, TEXTE.alarme.fehler.nichtGefunden],
    ['Unimplemented', Code.Unimplemented, TEXTE.alarme.fehler.nichtUnterstuetzt],
  ])('maps %s to its alert-specific message with raw detail', (_name, code, message) => {
    const err = new ConnectError('field rule.name invalid', code);
    expect(alertsError(err)).toEqual({ message, detail: 'field rule.name invalid' });
  });

  it.each([
    ['Unavailable', Code.Unavailable],
    ['DeadlineExceeded', Code.DeadlineExceeded],
    ['ResourceExhausted', Code.ResourceExhausted],
    ['Unauthenticated', Code.Unauthenticated],
    ['Internal', Code.Internal],
  ])('delegates %s to the generic errorMessage while keeping detail', (_name, code) => {
    const err = new ConnectError('raw reason', code);
    expect(alertsError(err)).toEqual({
      message: errorMessage(err),
      detail: 'raw reason',
    });
  });

  it('handles non-Connect errors via fallback', () => {
    const err = new Error('boom');
    expect(alertsError(err)).toEqual({
      message: errorMessage(err),
      detail: 'boom',
    });
  });
});

describe('alertsErrorText', () => {
  it('appends detail in parentheses when present', () => {
    const err = new ConnectError('threshold > 100', Code.InvalidArgument);
    expect(alertsErrorText(err)).toBe(`${TEXTE.alarme.fehler.ungueltig} (threshold > 100)`);
  });

  it('returns only the message when detail is empty', () => {
    const err = new TypeError('Failed to fetch');
    expect(alertsErrorText(err)).toBe(TEXTE.fehler.netzwerk);
  });
});
