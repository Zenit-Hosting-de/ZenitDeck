import { Code } from '@connectrpc/connect';
import {
  errorCode,
  errorDetail,
  errorMessage,
  isFreshMfaRequired,
  isNetworkError,
} from '../../core/api/errors';
import { TEXTE } from '../../i18n/texte';

/** Why an UpdateService call failed, as far as the UI distinguishes it. */
export type UpdatesErrorKind =
  | 'offline'
  | 'forbidden'
  | 'freshMfa'
  | 'invalid'
  | 'precondition'
  | 'confirmName'
  | 'notFound'
  | 'unsupported'
  | 'unauthenticated'
  | 'other';

/** An error of an UpdateService call, mapped for display. */
export interface UpdatesErrorView {
  readonly kind: UpdatesErrorKind;
  /** German sentence naming cause and next step. */
  readonly message: string;
  /** Raw message of the panel, for a detail line; empty when there is none. */
  readonly detail: string;
}

/** Panel message when confirm_name does not match. */
const CONFIRM_NAME_MARKER = 'confirm_name does not match';

/** Re-exported for callers that import it from here; the check lives in `core/api/errors`. */
export { isFreshMfaRequired };

/** Maps the error of an UpdateService call for display. */
export function updatesError(err: unknown): UpdatesErrorView {
  const detail = errorDetail(err);
  if (isNetworkError(err)) {
    return { kind: 'other', message: errorMessage(err), detail };
  }
  const F = TEXTE.updates.fehler;
  switch (errorCode(err)) {
    case Code.Unavailable:
      return { kind: 'offline', message: F.offline, detail };
    case Code.PermissionDenied:
      return isFreshMfaRequired(err)
        ? { kind: 'freshMfa', message: F.zweiterFaktor, detail }
        : { kind: 'forbidden', message: F.keineBerechtigung, detail };
    case Code.InvalidArgument:
      return { kind: 'invalid', message: F.ungueltig, detail };
    case Code.FailedPrecondition:
      return detail.includes(CONFIRM_NAME_MARKER)
        ? { kind: 'confirmName', message: F.nameFalsch, detail }
        : { kind: 'precondition', message: F.vorbedingung, detail };
    case Code.NotFound:
      return { kind: 'notFound', message: F.nichtGefunden, detail };
    case Code.Unimplemented:
      return { kind: 'unsupported', message: F.nichtUnterstuetzt, detail };
    case Code.Unauthenticated:
      return { kind: 'unauthenticated', message: errorMessage(err), detail };
    default:
      return { kind: 'other', message: errorMessage(err), detail };
  }
}
