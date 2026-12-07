import { Code } from '@connectrpc/connect';
import {
  errorCode,
  errorDetail,
  errorMessage,
  isFreshMfaRequired,
  isNetworkError,
} from '../../core/api/errors';
import { TEXTE } from '../../i18n/texte';

/** Why a TerminalService call failed, as far as the UI distinguishes it. */
export type TerminalErrorKind =
  | 'offline'
  | 'forbidden'
  | 'freshMfa'
  | 'policy'
  | 'invalid'
  | 'exhausted'
  | 'notFound'
  | 'unsupported'
  | 'unauthenticated'
  | 'other';

/** An error of a TerminalService call, mapped for display. */
export interface TerminalErrorView {
  readonly kind: TerminalErrorKind;
  /** German sentence naming cause and next step. */
  readonly message: string;
  /** Raw message of the panel, for a detail line; empty when there is none. */
  readonly detail: string;
}

/** Maps the error of a TerminalService call for display. */
export function terminalError(err: unknown): TerminalErrorView {
  const detail = errorDetail(err);
  if (isNetworkError(err)) {
    return { kind: 'other', message: errorMessage(err), detail };
  }
  const F = TEXTE.terminal.fehler;
  switch (errorCode(err)) {
    case Code.Unavailable:
      return { kind: 'offline', message: F.offline, detail };
    case Code.PermissionDenied:
      return isFreshMfaRequired(err)
        ? { kind: 'freshMfa', message: F.zweiterFaktor, detail }
        : { kind: 'forbidden', message: F.keineBerechtigung, detail };
    case Code.FailedPrecondition:
      return { kind: 'policy', message: F.richtlinie, detail };
    case Code.InvalidArgument:
      return { kind: 'invalid', message: F.ungueltig, detail };
    case Code.ResourceExhausted:
      return { kind: 'exhausted', message: F.zuViele, detail };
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
