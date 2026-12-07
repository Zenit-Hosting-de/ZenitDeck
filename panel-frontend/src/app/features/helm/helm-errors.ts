import { Code } from '@connectrpc/connect';
import {
  errorCode,
  errorDetail,
  errorMessage,
  isFreshMfaRequired,
  isNetworkError,
} from '../../core/api/errors';
import { TEXTE } from '../../i18n/texte';

/** An error of HelmService, mapped for display. */
export interface HelmErrorView {
  /** German sentence naming cause and next step. */
  readonly message: string;
  /** Raw panel message (untrusted, rendered as text only); empty when there is none. */
  readonly detail: string;
}

const READONLY_MARKER = 'readonly';
const PLAN_MARKER = 'plan';

/** Maps any error of a Helm call to a German message plus the raw detail. */
export function helmError(err: unknown): HelmErrorView {
  const F = TEXTE.helm.fehler;
  const detail = errorDetail(err);
  if (isNetworkError(err)) {
    return { message: errorMessage(err), detail };
  }
  const lower = detail.toLowerCase();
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
    case Code.AlreadyExists:
      return { message: F.existiert, detail };
    case Code.Aborted:
      return { message: lower.includes(PLAN_MARKER) ? F.planVeraltet : F.konflikt, detail };
    case Code.FailedPrecondition:
      return {
        message: lower.includes(READONLY_MARKER)
          ? F.nurLesen
          : lower.includes(PLAN_MARKER)
            ? F.planVeraltet
            : F.vorbedingung,
        detail,
      };
    case Code.ResourceExhausted:
      return { message: F.zuViel, detail };
    case Code.DeadlineExceeded:
      return { message: F.zeitueberschreitung, detail };
    case Code.Unauthenticated:
      return { message: errorMessage(err), detail };
    default:
      return { message: F.sonstiges, detail };
  }
}

/** One line for a toast: message plus detail. */
export function helmErrorText(err: unknown): string {
  const view = helmError(err);
  return view.detail ? `${view.message} (${view.detail})` : view.message;
}
