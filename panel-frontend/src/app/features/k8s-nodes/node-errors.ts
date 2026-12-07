import { Code } from '@connectrpc/connect';
import {
  errorCode,
  errorDetail,
  errorMessage,
  isFreshMfaRequired,
  isNetworkError,
} from '../../core/api/errors';
import { TEXTE } from '../../i18n/texte';

/** An error of K8sNodeService, mapped for display. */
export interface NodeErrorView {
  /** German sentence naming cause and next step. */
  readonly message: string;
  /** Raw panel message (untrusted, rendered as text only); empty when there is none. */
  readonly detail: string;
}

/** Panel message marker of a cluster imported in mode readonly. */
const READONLY_MARKER = 'readonly';

/** Maps any error of a node call to a German message plus the raw detail. */
export function nodeError(err: unknown): NodeErrorView {
  const F = TEXTE.k8sNodes.fehler;
  const detail = errorDetail(err);
  if (isNetworkError(err)) {
    return { message: errorMessage(err), detail };
  }
  switch (errorCode(err)) {
    case Code.Unavailable:
      return { message: F.offline, detail };
    case Code.PermissionDenied:
      return {
        message: isFreshMfaRequired(err) ? F.zweiterFaktor : F.keineBerechtigung,
        detail,
      };
    case Code.InvalidArgument:
      return { message: F.ungueltig, detail };
    case Code.NotFound:
      return { message: F.nichtGefunden, detail };
    case Code.Aborted:
      return { message: F.konflikt, detail };
    case Code.FailedPrecondition:
      return {
        message: detail.toLowerCase().includes(READONLY_MARKER) ? F.nurLesen : F.ungueltig,
        detail,
      };
    case Code.Unauthenticated:
      return { message: errorMessage(err), detail };
    default:
      return { message: F.sonstiges, detail };
  }
}

/** One line for a toast: message plus detail. */
export function nodeErrorText(err: unknown): string {
  const view = nodeError(err);
  return view.detail ? `${view.message} (${view.detail})` : view.message;
}
