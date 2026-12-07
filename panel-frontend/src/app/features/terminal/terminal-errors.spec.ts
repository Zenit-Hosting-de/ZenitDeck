import { Code, ConnectError } from '@connectrpc/connect';
import { terminalError } from './terminal-errors';
import { TEXTE } from '../../i18n/texte';

describe('terminalError', () => {
  const F = TEXTE.terminal.fehler;
  it.each([
    {
      name: 'offline',
      err: new ConnectError('server is not connected', Code.Unavailable),
      kind: 'offline',
      message: F.offline,
    },
    {
      name: 'fresh MFA',
      err: new ConnectError(
        'fresh second factor required: verify your TOTP code again',
        Code.PermissionDenied,
      ),
      kind: 'freshMfa',
      message: F.zweiterFaktor,
    },
    {
      name: 'role',
      err: new ConnectError('insufficient role', Code.PermissionDenied),
      kind: 'forbidden',
      message: F.keineBerechtigung,
    },
    {
      name: 'policy',
      err: new ConnectError(
        "the terminal is disabled by the server's local policy",
        Code.FailedPrecondition,
      ),
      kind: 'policy',
      message: F.richtlinie,
    },
    {
      name: 'invalid',
      err: new ConnectError('login_user must match', Code.InvalidArgument),
      kind: 'invalid',
      message: F.ungueltig,
    },
    {
      name: 'too many',
      err: new ConnectError('too many tickets', Code.ResourceExhausted),
      kind: 'exhausted',
      message: F.zuViele,
    },
    {
      name: 'not found',
      err: new ConnectError('server not found', Code.NotFound),
      kind: 'notFound',
      message: F.nichtGefunden,
    },
    {
      name: 'unimplemented',
      err: new ConnectError('', Code.Unimplemented),
      kind: 'unsupported',
      message: F.nichtUnterstuetzt,
    },
  ])('$name', ({ err, kind, message }) => {
    const view = terminalError(err);
    expect(view.kind).toBe(kind);
    expect(view.message).toBe(message);
    expect(view.detail).toBe(err.rawMessage);
  });

  it('maps network errors without detail', () => {
    const view = terminalError(new TypeError('Failed to fetch'));
    expect(view.kind).toBe('other');
    expect(view.detail).toBe('');
  });
});
