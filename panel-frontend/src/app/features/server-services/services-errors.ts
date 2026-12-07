import { Code } from '@connectrpc/connect';
import { errorCode, errorDetail, errorMessage, isNetworkError } from '../../core/api/errors';
import { TEXTE } from '../../i18n/texte';

/** Why a services call failed, as far as the UI distinguishes it. */
export type ServicesErrorKind =
  | 'offline'
  | 'rejected'
  | 'forbidden'
  | 'invalid'
  | 'unsupported'
  | 'unauthenticated'
  | 'other';

/** An error of a services call, mapped for display. */
export interface ServicesErrorView {
  readonly kind: ServicesErrorKind;
  /** German sentence naming cause and next step. */
  readonly message: string;
  /** Raw message of the panel, for a detail line; empty when there is none. */
  readonly detail: string;
}

/**
 * Maps the error of a ServiceUnitService call. The panel answers
 * `Unavailable` when the agent is not connected (offline), `FailedPrecondition`
 * when the agent rejected the signed action (its policy or a missing
 * "services" capability) and `PermissionDenied` when the role of the user is
 * too low. Everything else falls back to the generic texts.
 */
export function servicesError(err: unknown): ServicesErrorView {
  const detail = errorDetail(err);
  if (isNetworkError(err)) {
    return { kind: 'other', message: errorMessage(err), detail };
  }
  switch (errorCode(err)) {
    case Code.Unavailable:
      return { kind: 'offline', message: TEXTE.dienste.fehler.offline, detail };
    case Code.FailedPrecondition:
      return { kind: 'rejected', message: TEXTE.dienste.fehler.abgelehnt, detail };
    case Code.PermissionDenied:
      return { kind: 'forbidden', message: TEXTE.dienste.fehler.keineBerechtigung, detail };
    case Code.InvalidArgument:
      return { kind: 'invalid', message: TEXTE.dienste.fehler.ungueltig, detail };
    case Code.Unimplemented:
      return { kind: 'unsupported', message: TEXTE.dienste.fehler.nichtUnterstuetzt, detail };
    case Code.Unauthenticated:
      return { kind: 'unauthenticated', message: errorMessage(err), detail };
    default:
      return { kind: 'other', message: errorMessage(err), detail };
  }
}

/** True if retrying the same request cannot succeed without a change by the user or an admin. */
export function isPermanent(kind: ServicesErrorKind): boolean {
  return kind === 'rejected' || kind === 'forbidden' || kind === 'invalid' || kind === 'unsupported';
}
