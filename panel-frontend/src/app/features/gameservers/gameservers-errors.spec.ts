import { Code, ConnectError } from '@connectrpc/connect';
import { describe, expect, it } from 'vitest';
import { StepUpCanceledError } from '../../shared/step-up/step-up';
import { gameserversError, gameserversErrorText } from './gameservers-errors';
import { TEXTE } from '../../i18n/texte';

const F = TEXTE.gameserver.fehler;

describe('gameserversError', () => {
  const cases: { code: Code; message: string; kind: string; text: string }[] = [
    {
      code: Code.Unavailable,
      message: 'gameservers: server is not connected',
      kind: 'offline',
      text: F.offline,
    },
    {
      code: Code.Unavailable,
      message: 'gameservers are disabled',
      kind: 'offline',
      text: F.deaktiviert,
    },
    {
      code: Code.FailedPrecondition,
      message: 'state: instance is installing',
      kind: 'rejected',
      text: F.abgelehnt,
    },
    {
      code: Code.PermissionDenied,
      message: 'insufficient role',
      kind: 'forbidden',
      text: F.keineBerechtigung,
    },
    { code: Code.InvalidArgument, message: 'invalid: port', kind: 'invalid', text: F.ungueltig },
    { code: Code.NotFound, message: 'not found', kind: 'notFound', text: F.nichtGefunden },
    {
      code: Code.AlreadyExists,
      message: 'conflict: port 25565',
      kind: 'conflict',
      text: F.konflikt,
    },
    { code: Code.ResourceExhausted, message: 'limit', kind: 'limit', text: F.limit },
  ];
  for (const c of cases) {
    it(`${Code[c.code]}: ${c.message}`, () => {
      const v = gameserversError(new ConnectError(c.message, c.code));
      expect(v.kind).toBe(c.kind);
      expect(v.message).toBe(c.text);
      expect(v.detail).toBe(c.message);
    });
  }

  it('maps fresh MFA PermissionDenied to freshMfa instead of forbidden', () => {
    const err = new ConnectError(
      'fresh second factor required: delete gameserver',
      Code.PermissionDenied,
    );
    const v = gameserversError(err);
    expect(v.kind).toBe('freshMfa');
    expect(v.message).not.toBe(F.keineBerechtigung);
    expect(v.message).toContain('zweiten Faktor');
    expect(v.detail).toBe('fresh second factor required: delete gameserver');
  });

  it('maps StepUpCanceledError to mfaCanceled without raw detail', () => {
    const v = gameserversError(new StepUpCanceledError());
    expect(v.kind).toBe('mfaCanceled');
    expect(v.message).toContain('abgebrochen');
    expect(v.detail).toBe('');
  });

  it('maps Aborted to conflict, Unauthenticated to unauthenticated, and network/other errors to other', () => {
    expect(gameserversError(new ConnectError('version mismatch', Code.Aborted)).kind).toBe(
      'conflict',
    );
    expect(gameserversError(new ConnectError('expired', Code.Unauthenticated)).kind).toBe(
      'unauthenticated',
    );
    expect(gameserversError(new ConnectError('boom', Code.Internal)).kind).toBe('other');
    expect(gameserversError(new TypeError('Failed to fetch')).kind).toBe('other');
  });

  it('joins message and detail, omitting parentheses when detail is empty', () => {
    expect(gameserversErrorText(new ConnectError('port 25565 in use', Code.AlreadyExists))).toBe(
      `${F.konflikt} (port 25565 in use)`,
    );
    const canceled = gameserversError(new StepUpCanceledError());
    expect(gameserversErrorText(new StepUpCanceledError())).toBe(canceled.message);
    expect(gameserversErrorText(new StepUpCanceledError())).not.toContain('(');
  });
});

