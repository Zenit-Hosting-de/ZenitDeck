import { Code, ConnectError } from '@connectrpc/connect';
import { TEXTE } from '../../i18n/texte';
import {
  errorCode,
  errorDetail,
  errorMessage,
  isFreshMfaRequired,
  isNetworkError,
  isSessionExpired,
  isUnauthenticated,
} from './errors';

describe('errors', () => {
  it.each([
    { name: 'unavailable', err: new ConnectError('down', Code.Unavailable), want: TEXTE.fehler.nichtVerfuegbar },
    { name: 'permission', err: new ConnectError('no', Code.PermissionDenied), want: TEXTE.fehler.keineBerechtigung },
    { name: 'not found', err: new ConnectError('x', Code.NotFound), want: TEXTE.fehler.nichtGefunden },
    { name: 'invalid', err: new ConnectError('x', Code.InvalidArgument), want: TEXTE.fehler.ungueltig },
    { name: 'unauthenticated', err: new ConnectError('x', Code.Unauthenticated), want: TEXTE.app.sitzungAbgelaufen },
    { name: 'internal', err: new ConnectError('x', Code.Internal), want: TEXTE.fehler.allgemein },
    { name: 'plain error', err: new Error('boom'), want: TEXTE.fehler.allgemein },
    { name: 'fetch failure', err: new TypeError('Failed to fetch'), want: TEXTE.fehler.netzwerk },
    {
      name: 'wrapped fetch failure',
      err: new ConnectError('x', Code.Unknown, undefined, undefined, new TypeError('Failed to fetch')),
      want: TEXTE.fehler.netzwerk,
    },
  ])('errorMessage for $name', ({ err, want }) => {
    expect(errorMessage(err)).toBe(want);
  });

  it('detects unauthenticated errors', () => {
    expect(isUnauthenticated(new ConnectError('x', Code.Unauthenticated))).toBe(true);
    expect(isUnauthenticated(new ConnectError('x', Code.NotFound))).toBe(false);
    expect(isUnauthenticated(new Error('x'))).toBe(false);
  });

  it('exposes code and raw message', () => {
    const err = new ConnectError('server gone', Code.NotFound);
    expect(errorCode(err)).toBe(Code.NotFound);
    expect(errorDetail(err)).toBe('server gone');
    expect(errorDetail(new TypeError('x'))).toBe('');
    expect(isNetworkError(err)).toBe(false);
  });

  it.each([
    {
      name: 'fresh second factor',
      err: new ConnectError('fresh second factor required: verify your TOTP code again', Code.PermissionDenied),
      want: true,
    },
    {
      name: 'fresh second factor for a reboot rollout',
      err: new ConnectError(
        'rollouts that may reboot servers require a fresh second factor',
        Code.PermissionDenied,
      ),
      want: true,
    },
    {
      name: 'admin role for a reboot rollout',
      err: new ConnectError('rollouts that may reboot servers require the admin role', Code.PermissionDenied),
      want: false,
    },
    { name: 'missing role', err: new ConnectError('requires the admin role', Code.PermissionDenied), want: false },
    {
      name: 'same text with another code',
      err: new ConnectError('fresh second factor required', Code.FailedPrecondition),
      want: false,
    },
    { name: 'network failure', err: new TypeError('Failed to fetch'), want: false },
  ])('isFreshMfaRequired for $name is $want', ({ err, want }) => {
    expect(isFreshMfaRequired(err)).toBe(want);
  });

  it.each([
    { name: 'not authenticated', err: new ConnectError('not authenticated', Code.Unauthenticated), want: true },
    { name: 'second factor required', err: new ConnectError('second factor required', Code.Unauthenticated), want: true },
    { name: 'session expired', err: new ConnectError('session expired', Code.Unauthenticated), want: true },
    { name: 'empty message', err: new ConnectError('', Code.Unauthenticated), want: true },
    { name: 'invalid credentials', err: new ConnectError('invalid credentials', Code.Unauthenticated), want: false },
    { name: 'invalid code', err: new ConnectError('invalid code', Code.Unauthenticated), want: false },
    { name: 'invalid argument', err: new ConnectError('not authenticated', Code.InvalidArgument), want: false },
    { name: 'network failure', err: new TypeError('Failed to fetch'), want: false },
  ])('isSessionExpired for $name is $want', ({ err, want }) => {
    expect(isSessionExpired(err)).toBe(want);
  });
});
