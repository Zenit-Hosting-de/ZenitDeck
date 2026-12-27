import { Code } from '@connectrpc/connect';
import {
  errorCode,
  errorDetail,
  errorMessage,
  isFreshMfaRequired,
  isNetworkError,
} from '../../core/api/errors';
import { TEXTE } from '../../i18n/texte';

const FRESH_MFA_MESSAGE =
  'Für diese Aktion ist eine frische Bestätigung mit dem zweiten Faktor nötig. Versuche es erneut und gib den Einmalcode ein.';

/** Why a container call failed, as far as the UI distinguishes it. */
export type ContainersErrorKind =
  | 'offline'
  | 'rejected'
  | 'forbidden'
  | 'freshMfa'
  | 'invalid'
  | 'notFound'
  | 'conflict'
  | 'unsupported'
  | 'unauthenticated'
  | 'other';

/** An error of a container or compose call, mapped for display. */
export interface ContainersErrorView {
  readonly kind: ContainersErrorKind;
  /** German sentence naming cause and next step. */
  readonly message: string;
  /** Raw message of the panel, for a detail line; empty when there is none. */
  readonly detail: string;
}

/**
 * Maps the error of a ContainerService/ComposeService call: `Unavailable`
 * = agent offline, `FailedPrecondition` = the agent rejected the signed
 * action (policy, no runtime), `PermissionDenied` = role too low,
 * `Aborted`/`AlreadyExists` = conflict (in use, version mismatch).
 */
export function containersError(err: unknown): ContainersErrorView {
  const detail = errorDetail(err);
  const F = TEXTE.container.fehler;
  if (isNetworkError(err)) {
    return { kind: 'other', message: errorMessage(err), detail };
  }
  switch (errorCode(err)) {
    case Code.Unavailable:
      return { kind: 'offline', message: F.offline, detail };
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
    case Code.Aborted:
    case Code.AlreadyExists:
      return { kind: 'conflict', message: F.konflikt, detail };
    case Code.Unimplemented:
      return { kind: 'unsupported', message: F.nichtUnterstuetzt, detail };
    case Code.Unauthenticated:
      return { kind: 'unauthenticated', message: errorMessage(err), detail };
    default:
      return { kind: 'other', message: errorMessage(err), detail };
  }
}
