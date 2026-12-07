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

/** Why an AccountService or SSHKeyLibraryService call failed, as far as the UI distinguishes it. */
export type AccountsErrorKind =
  | 'offline'
  | 'forbidden'
  | 'freshMfa'
  | 'mfaCanceled'
  | 'invalid'
  | 'precondition'
  | 'protected'
  | 'confirmName'
  | 'conflict'
  | 'notFound'
  | 'unsupported'
  | 'unauthenticated'
  | 'other';

/** An error mapped for display. */
export interface AccountsErrorView {
  readonly kind: AccountsErrorKind;
  /** German sentence naming cause and next step. */
  readonly message: string;
  /** Raw message of the panel for a detail line; empty when there is none. */
  readonly detail: string;
}

const CONFIRM_NAME_MARKER = 'confirm_name';
const PROTECTED_MARKERS = ['protected', 'cannot be managed through zenitdeck'];

/** Maps the error of an accounts or SSH key call for display. */
export function accountsError(err: unknown): AccountsErrorView {
  const F = TEXTE.accounts.fehler;
  if (err instanceof StepUpCanceledError) {
    return { kind: 'mfaCanceled', message: F.zweiterFaktor, detail: '' };
  }
  const detail = errorDetail(err);
  if (isNetworkError(err)) {
    return { kind: 'other', message: errorMessage(err), detail };
  }
  const lower = detail.toLowerCase();
  switch (errorCode(err)) {
    case Code.Unavailable:
      return { kind: 'offline', message: F.offline, detail };
    case Code.PermissionDenied:
      if (isFreshMfaRequired(err)) {
        return { kind: 'freshMfa', message: F.zweiterFaktor, detail };
      }
      return PROTECTED_MARKERS.some((m) => lower.includes(m))
        ? { kind: 'protected', message: F.geschuetzt, detail }
        : { kind: 'forbidden', message: F.keineBerechtigung, detail };
    case Code.InvalidArgument:
      return lower.includes(CONFIRM_NAME_MARKER)
        ? { kind: 'confirmName', message: F.nameFalsch, detail }
        : { kind: 'invalid', message: F.ungueltig, detail };
    case Code.FailedPrecondition:
      if (lower.includes(CONFIRM_NAME_MARKER)) {
        return { kind: 'confirmName', message: F.nameFalsch, detail };
      }
      return PROTECTED_MARKERS.some((m) => lower.includes(m))
        ? { kind: 'protected', message: F.geschuetzt, detail }
        : { kind: 'precondition', message: F.vorbedingung, detail };
    case Code.AlreadyExists:
      return { kind: 'conflict', message: F.existiert, detail };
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
