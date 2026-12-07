import { Code, ConnectError } from '@connectrpc/connect';
import { describe, expect, it } from 'vitest';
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

  it('joins message and detail', () => {
    expect(gameserversErrorText(new ConnectError('port 25565 in use', Code.AlreadyExists))).toBe(
      `${F.konflikt} (port 25565 in use)`,
    );
  });
});
