import { Code } from '@connectrpc/connect';
import {
  errorCode,
  errorDetail,
  errorMessage,
  isFreshMfaRequired,
  isNetworkError,
} from '../../core/api/errors';
import { StepUpCanceledError } from '../../shared/step-up/step-up';
import { TEXTE } from '../../i18n/texte';

const FRESH_MFA_MESSAGE =
  'Für diese Aktion ist eine frische Bestätigung mit dem zweiten Faktor nötig. Versuche es erneut und gib den Einmalcode ein.';
const STEP_UP_CANCELED_MESSAGE = 'Die Bestätigung mit dem zweiten Faktor wurde abgebrochen.';

/** Why a gameserver call failed, as far as the UI distinguishes it. */
export type GameserversErrorKind =
  | 'offline'
  | 'rejected'
  | 'forbidden'
  | 'freshMfa'
  | 'mfaCanceled'
  | 'invalid'
  | 'notFound'
  | 'conflict'
  | 'limit'
  | 'unauthenticated'
  | 'other';

/** An error of a GameserverService call, mapped for display. */
export interface GameserversErrorView {
  readonly kind: GameserversErrorKind;
  /** German sentence naming cause and next step. */
  readonly message: string;
  /** Raw message of the panel, for a detail line; empty when there is none. */
  readonly detail: string;
}

/**
 * Maps the error of a GameserverService call (panel/internal/gameserversapi
 * toConnect): `Unavailable` = agent offline or feature disabled,
 * `FailedPrecondition` = state or agent rejected, `AlreadyExists` = name,
 * port or version conflict, `ResourceExhausted` = limit.
 */
export function gameserversError(err: unknown): GameserversErrorView {
  if (err instanceof StepUpCanceledError) {
    return { kind: 'mfaCanceled', message: STEP_UP_CANCELED_MESSAGE, detail: '' };
  }
  const detail = errorDetail(err);
  const F = TEXTE.gameserver.fehler;
  if (isNetworkError(err)) {
    return { kind: 'other', message: errorMessage(err), detail };
  }
  switch (errorCode(err)) {
    case Code.Unavailable:
      return {
        kind: 'offline',
        message: /disabled/.test(detail) ? F.deaktiviert : F.offline,
        detail,
      };
    case Code.FailedPrecondition:
      return { kind: 'rejected', message: F.abgelehnt, detail };
    case Code.PermissionDenied:
      return isFreshMfaRequired(err)
        ? { kind: 'freshMfa', message: FRESH_MFA_MESSAGE, detail }
        : { kind: 'forbidden', message: F.keineBerechtigung, detail };
    case Code.InvalidArgument:
      return { kind: 'invalid', message: F.ungueltig, detail };
    case Code.NotFound:
      return { kind: 'notFound', message: F.nichtGefunden, detail };
    case Code.AlreadyExists:
    case Code.Aborted:
      return { kind: 'conflict', message: F.konflikt, detail };
    case Code.ResourceExhausted:
      return { kind: 'limit', message: F.limit, detail };
    case Code.Unauthenticated:
      return { kind: 'unauthenticated', message: errorMessage(err), detail };
    default:
      return { kind: 'other', message: errorMessage(err), detail };
  }
}

/** One line for a toast: message plus the panel's detail, if any. */
export function gameserversErrorText(err: unknown): string {
  const v = gameserversError(err);
  return v.detail ? `${v.message} (${v.detail})` : v.message;
}
