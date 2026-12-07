import { Code, ConnectError } from '@connectrpc/connect';
import { TEXTE } from '../../i18n/texte';
import { isFreshMfaRequired, updatesError } from './updates-errors';

const F = TEXTE.updates.fehler;
const FRESH = 'fresh second factor required: verify your TOTP code again';

describe('updatesError', () => {
  it.each([
    {
      name: 'offline',
      err: new ConnectError('agent not connected', Code.Unavailable),
      kind: 'offline',
      message: F.offline,
    },
    {
      name: 'forbidden',
      err: new ConnectError('role', Code.PermissionDenied),
      kind: 'forbidden',
      message: F.keineBerechtigung,
    },
    {
      name: 'fresh mfa',
      err: new ConnectError(FRESH, Code.PermissionDenied),
      kind: 'freshMfa',
      message: F.zweiterFaktor,
    },
    {
      name: 'invalid',
      err: new ConnectError('bad', Code.InvalidArgument),
      kind: 'invalid',
      message: F.ungueltig,
    },
    {
      name: 'confirm name',
      err: new ConnectError('confirm_name does not match the server name', Code.FailedPrecondition),
      kind: 'confirmName',
      message: F.nameFalsch,
    },
    {
      name: 'precondition',
      err: new ConnectError('job finished', Code.FailedPrecondition),
      kind: 'precondition',
      message: F.vorbedingung,
    },
    {
      name: 'not found',
      err: new ConnectError('x', Code.NotFound),
      kind: 'notFound',
      message: F.nichtGefunden,
    },
    {
      name: 'unimplemented',
      err: new ConnectError('x', Code.Unimplemented),
      kind: 'unsupported',
      message: F.nichtUnterstuetzt,
    },
    {
      name: 'unauthenticated',
      err: new ConnectError('x', Code.Unauthenticated),
      kind: 'unauthenticated',
      message: TEXTE.app.sitzungAbgelaufen,
    },
    {
      name: 'internal',
      err: new ConnectError('x', Code.Internal),
      kind: 'other',
      message: TEXTE.fehler.allgemein,
    },
    {
      name: 'network',
      err: new TypeError('Failed to fetch'),
      kind: 'other',
      message: TEXTE.fehler.netzwerk,
    },
  ])('maps $name', ({ err, kind, message }) => {
    const view = updatesError(err);
    expect(view.kind).toBe(kind);
    expect(view.message).toBe(message);
  });

  it('keeps the raw panel message as detail', () => {
    expect(updatesError(new ConnectError('agent busy', Code.Unavailable)).detail).toBe(
      'agent busy',
    );
  });
});

describe('isFreshMfaRequired', () => {
  it.each([
    { name: 'fresh mfa', err: new ConnectError(FRESH, Code.PermissionDenied), want: true },
    {
      name: 'upper case',
      err: new ConnectError('Fresh Second Factor Required', Code.PermissionDenied),
      want: true,
    },
    {
      name: 'plain denial',
      err: new ConnectError('requires the admin role', Code.PermissionDenied),
      want: false,
    },
    { name: 'other code', err: new ConnectError(FRESH, Code.InvalidArgument), want: false },
    { name: 'network', err: new TypeError('Failed to fetch'), want: false },
  ])('$name -> $want', ({ err, want }) => {
    expect(isFreshMfaRequired(err)).toBe(want);
  });
});
