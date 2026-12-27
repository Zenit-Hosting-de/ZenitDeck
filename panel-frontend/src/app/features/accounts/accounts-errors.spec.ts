import { Code, ConnectError } from '@connectrpc/connect';
import { StepUpCanceledError } from '../../shared/step-up/step-up';
import { accountsError } from './accounts-errors';
import { TEXTE } from '../../i18n/texte';

const F = TEXTE.accounts.fehler;

describe('accountsError', () => {
  it.each([
    {
      err: new ConnectError('agent offline', Code.Unavailable),
      kind: 'offline',
      message: F.offline,
    },
    {
      err: new ConnectError('fresh second factor required: verify again', Code.PermissionDenied),
      kind: 'freshMfa',
      message: F.zweiterFaktor,
    },
    {
      err: new ConnectError('user "root" is protected', Code.PermissionDenied),
      kind: 'protected',
      message: F.geschuetzt,
    },
    {
      err: new ConnectError('role operator required', Code.PermissionDenied),
      kind: 'forbidden',
      message: F.keineBerechtigung,
    },
    {
      err: new ConnectError('confirm_name does not match', Code.InvalidArgument),
      kind: 'confirmName',
      message: F.nameFalsch,
    },
    {
      err: new ConnectError('invalid name "X"', Code.InvalidArgument),
      kind: 'invalid',
      message: F.ungueltig,
    },
    {
      err: new ConnectError(
        'membership of group "root" cannot be managed through ZenitDeck',
        Code.FailedPrecondition,
      ),
      kind: 'protected',
      message: F.geschuetzt,
    },
    {
      err: new ConnectError('user has running processes', Code.FailedPrecondition),
      kind: 'precondition',
      message: F.vorbedingung,
    },
    {
      err: new ConnectError('name taken', Code.AlreadyExists),
      kind: 'conflict',
      message: F.existiert,
    },
    {
      err: new ConnectError('no such user', Code.NotFound),
      kind: 'notFound',
      message: F.nichtGefunden,
    },
    {
      err: new ConnectError('module users missing', Code.Unimplemented),
      kind: 'unsupported',
      message: F.nichtUnterstuetzt,
    },
    { err: new StepUpCanceledError(), kind: 'mfaCanceled', message: F.zweiterFaktor },
  ])('$kind', ({ err, kind, message }) => {
    const view = accountsError(err);
    expect(view.kind).toBe(kind);
    expect(view.message).toBe(message);
  });

  it('keeps the raw panel message as detail', () => {
    expect(accountsError(new ConnectError('invalid name "X"', Code.InvalidArgument)).detail).toBe(
      'invalid name "X"',
    );
  });

  it('maps FailedPrecondition confirm_name, Unauthenticated, network, and generic errors', () => {
    expect(
      accountsError(new ConnectError('confirm_name mismatch', Code.FailedPrecondition)),
    ).toMatchObject({ kind: 'confirmName', message: F.nameFalsch });
    expect(accountsError(new ConnectError('expired', Code.Unauthenticated)).kind).toBe(
      'unauthenticated',
    );
    expect(accountsError(new TypeError('Failed to fetch'))).toMatchObject({
      kind: 'other',
      detail: '',
    });
    expect(accountsError(new ConnectError('boom', Code.Internal))).toMatchObject({
      kind: 'other',
      detail: 'boom',
    });
  });
});
